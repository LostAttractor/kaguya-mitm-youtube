// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"crypto/sha256"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/dnscache"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	keyEntries      = 256
	keyBytes        = 256 << 10
	defaultKeyTTL   = time.Hour
	maxKeyTTL       = 24 * time.Hour
	refreshWindow   = 5 * time.Minute
	refreshCooldown = time.Minute
)

type clientID struct {
	id  string
	app uint8
}
type keyID struct {
	client    clientID
	encrypted [32]byte
}
type keyMaterial [32]byte
type observedKey struct {
	encrypted [32]byte
	key       keyMaterial
	ttl       time.Duration
}
type refreshState struct {
	readyUntil time.Time
	last       time.Time
	attempts   uint8
}

type keyState struct {
	mu      sync.Mutex
	keys    *dnscache.Store[keyID, keyMaterial]
	refresh *dnscache.Store[clientID, refreshState]
}

func newKeyState() *keyState {
	return &keyState{keys: dnscache.NewStore[keyID, keyMaterial](keyEntries, keyBytes), refresh: dnscache.NewStore[clientID, refreshState](keyEntries, keyBytes)}
}

func (s *keyState) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys = dnscache.NewStore[keyID, keyMaterial](0, 0)
	s.refresh = dnscache.NewStore[clientID, refreshState](0, 0)
	return nil
}

func (s *keyState) cachedKeys() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keys == nil {
		return 0
	}
	return s.keys.Snapshot().Entries
}

func identify(ex *plugin.HTTPExchange) (clientID, bool) {
	if ex == nil {
		return clientID{}, false
	}
	// Reject multicast MACs even if Flow.SourceMAC was populated synthetically.
	if ex.Flow.SourceMAC != [6]byte{} && ex.Flow.SourceMAC[0]&1 != 0 {
		ex = new(*ex)
		ex.Flow.SourceMAC = [6]byte{}
	}
	id := ex.ClientID()
	if id == "" {
		return clientID{}, false
	}
	c := clientID{id: id}
	if ex.Request != nil && ex.Request.Head != nil {
		ua := strings.ToLower(ex.Request.Head.UserAgent())
		if strings.Contains(ua, "youtubemusic") || strings.Contains(ua, "youtube.music") {
			c.app = 1
		}
	}
	return c, true
}

func (s *keyState) observe(c clientID, key observedKey, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	expires := now.Add(key.ttl)
	s.keys.Put(keyID{c, key.encrypted}, dnscache.Record[keyMaterial]{Value: key.key, ReceivedAt: now, Expires: expires}, 256)
	s.refresh.Put(c, dnscache.Record[refreshState]{Value: refreshState{readyUntil: expires}, ReceivedAt: now, Expires: expires}, 256)
}

func (s *keyState) selectKey(c clientID, encrypted []byte, now time.Time) (keyMaterial, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(encrypted) == 0 || len(encrypted) > 4096 {
		return keyMaterial{}, false
	}
	r, ok := s.keys.Get(keyID{c, sha256.Sum256(encrypted)}, now)
	if ok {
		return r.Value, true
	}
	state, found := s.refresh.Get(c, now)
	if !found || !state.Value.readyUntil.IsZero() {
		state = dnscache.Record[refreshState]{ReceivedAt: now, Expires: now.Add(refreshWindow)}
	}
	state.Value.readyUntil = time.Time{}
	s.refresh.Put(c, state, 256)
	return keyMaterial{}, false
}

func (s *keyState) shouldRefresh(c clientID, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.refresh.Get(c, now)
	if !ok {
		r = dnscache.Record[refreshState]{ReceivedAt: now, Expires: now.Add(refreshWindow)}
	}
	v := &r.Value
	if now.Before(v.readyUntil) || v.attempts >= 3 || !v.last.IsZero() && now.Sub(v.last) < refreshCooldown {
		return false
	}
	v.last = now
	v.attempts++
	s.refresh.Put(c, r, 256)
	return true
}

func parseConfigKey(data []byte) (observedKey, error) {
	var key observedKey
	for _, n := range []protowire.Number{1, 16, 7, 138536474, 146311580} {
		b, ok, err := fieldBytes(data, n)
		if err != nil {
			return key, err
		}
		if !ok {
			return key, errUnknown
		}
		data = b
	}
	client, ok, err := fieldBytes(data, 1)
	if err != nil || !ok || len(client) != 32 {
		return key, errUnknown
	}
	encrypted, ok, err := fieldBytes(data, 2)
	if err != nil || !ok || len(encrypted) == 0 || len(encrypted) > 4096 {
		return key, errUnknown
	}
	ttl, present, err := fieldUint(data, 3)
	if err != nil || present && (ttl == 0 || ttl >= 1<<63) {
		return key, errUnknown
	}
	key.ttl = defaultKeyTTL
	if present {
		key.ttl = time.Duration(min(ttl, uint64(maxKeyTTL/time.Second))) * time.Second
	}
	copy(key.key[:], client)
	key.encrypted = sha256.Sum256(encrypted)
	return key, nil
}

func requestKey(data []byte) ([]byte, error) {
	inner, ok, err := fieldBytes(data, 3)
	if err != nil || !ok {
		return nil, errUnknown
	}
	key, ok, err := fieldBytes(inner, 5)
	if err != nil || !ok || len(key) == 0 || len(key) > 4096 {
		return nil, errUnknown
	}
	return key, nil
}

var errUnknown = errors.New("unrecognized youtube message")
