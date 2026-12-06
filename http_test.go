// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/component/pluginhost"
	"github.com/LostAttractor/kaguya/pkg/config_parser"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/protobuf/encoding/protowire"
)

var testFlow = plugin.Flow{Host: "unrelated.test", Port: 443, Source: netip.MustParseAddrPort("192.0.2.1:1234")}

func configFixture(key keyMaterial, id []byte, ttl uint64) []byte {
	b := ytJoin(ytBytes(1, key[:]), ytBytes(2, id), ytUint(3, ttl))
	for _, n := range []protowire.Number{146311580, 138536474, 7, 16, 1} {
		b = ytBytes(n, b)
	}
	return b
}

func testResponse(data []byte, typ string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {typ}, "Etag": {"old"}, "Last-Modified": {"old"}, "Accept-Ranges": {"bytes"}}, Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data))}
}
func execute(t testing.TB, p *youtube, url string, requestBody []byte, response *http.Response) *http.Response {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(requestBody))
	if err != nil {
		t.Fatal(err)
	}
	req, forward := plugin.NewHostHTTPRequest(r, plugin.HTTPRequestOptions{Budget: p.budget})
	ex := (&plugin.HTTPExchange{Request: req, Flow: testFlow}).WithStep("", p.observation.logger, nil)
	out, err := p.handle(t.Context(), ex, func(_ context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
		wire := forwardRequest(t, forward)
		if wire.Body != nil {
			got, err := io.ReadAll(wire.Body)
			wire.Body.Close()
			if err != nil || !bytes.Equal(got, requestBody) {
				t.Errorf("request body was changed: %v", err)
			}
		}
		return e.NewResponse(response), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return takeResponse(t, out)
}

func forwardRequest(t testing.TB, forward func() (*http.Request, error)) *http.Request {
	t.Helper()
	r, err := forward()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func takeResponse(t testing.TB, response *plugin.HTTPResponse) *http.Response {
	t.Helper()
	r, _, err := plugin.TakeHTTPResponse(response)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func assertPassthrough(t *testing.T, method string, resp *http.Response, original []byte) {
	t.Helper()
	defer resp.Body.Close()
	want := original
	if method == http.MethodHead {
		if resp.Body != http.NoBody || resp.ContentLength != int64(len(original)) {
			t.Fatalf("HEAD body or representation length changed: %T, %d", resp.Body, resp.ContentLength)
		}
		want = nil
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(got, want) || resp.Header.Get("ETag") != "old" {
		t.Fatalf("%s bypass: body=%q, ETag=%q, err=%v", method, got, resp.Header.Get("ETag"), err)
	}
}

func TestHTTPConfigToEncryptedPlayback(t *testing.T) {
	budget := membuffer.NewBudget(128 << 20)
	p := newTestYouTube(budget)
	id := []byte("test encrypted key")
	configuration := configFixture(testKey, id, 3600)
	resp := execute(t, p, "https://youtubei.googleapis.com/youtubei/v1/config", nil, testResponse(configuration, "application/x-protobuf"))
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || !bytes.Equal(got, configuration) || resp.Header.Get("ETag") != "old" {
		t.Fatal("configuration response changed", err)
	}
	h, d, want := testOnesie(t, 25, 1, true)
	input := ytJoin(frame(10, h), frame(11, d), frame(21, []byte("media")))
	response := testResponse(input, "application/vnd.yt-ump")
	response.Trailer = http.Header{"Digest": {"old"}, "X-Test": {"keep"}}
	resp = execute(t, p, "https://rr1.googlevideo.com/initplayback?ack=1", ytBytes(3, ytBytes(5, id)), response)
	if resp.ContentLength != -1 || resp.Header.Get("ETag") != "" || resp.Header.Get("Last-Modified") != "" {
		t.Fatal(resp.Header, resp.ContentLength)
	}
	got, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	parts := frames(t, got)
	if !bytes.Equal(decryptedPart(t, 25, 1, parts[0].data, parts[1].data), want) {
		t.Fatal("encrypted playback path was not filtered")
	}
	if resp.Trailer.Get("Digest") != "" || resp.Trailer.Get("X-Test") != "keep" {
		t.Fatal(resp.Trailer)
	}
	if budget.Status().Used != 0 {
		t.Fatal(budget.Status())
	}
}

func TestHTTPPlayerEncodingAndNoChange(t *testing.T) {
	for _, algorithm := range []uint64{0, 1, 2} {
		for _, ads := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/%v", algorithm, ads), func(t *testing.T) {
				plain := ytPlayer()
				if ads {
					plain = ytPlayer(ytPlacement(), ytSlot())
				}
				input := testCompress(t, plain, algorithm)
				budget := membuffer.NewBudget(128 << 20)
				p := newTestYouTube(budget)
				response := testResponse(input, "application/x-protobuf")
				if algorithm == 1 {
					response.Header.Set("Content-Encoding", "gzip")
				} else if algorithm == 2 {
					response.Header.Set("Content-Encoding", "br")
				}
				resp := execute(t, p, "https://youtubei-att.googleapis.com/youtubei/v1/player", nil, response)
				got, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if ads {
					if !bytes.Equal(got, ytPlayer()) || resp.Header.Get("ETag") != "" || resp.Header.Get("Content-Encoding") != "" {
						t.Fatal("incorrect filtered response", resp.Header)
					}
				} else {
					if !bytes.Equal(got, input) || resp.Header.Get("ETag") != "old" {
						t.Fatal("ad-free response was rewritten")
					}
				}
				if budget.Status().Used != 0 {
					t.Fatal(budget.Status())
				}
			})
		}
	}
}

func TestHTTPExactScopeAndConservativeBypass(t *testing.T) {
	input := ytPlayer(ytPlacement())
	for _, url := range []string{"https://youtubei.googleapis.com/youtubei/v1/player/ad_break", "https://youtubei.googleapis.com/youtubei/v1/player/extra", "https://youtubei.googleapis.com/youtubei/v1/pl%61yer", "https://youtubei.googleapis.com.evil.test/youtubei/v1/player", "https://youtubei.googleapis.com:8443/youtubei/v1/player", "http://youtubei.googleapis.com/youtubei/v1/player", "https://rr1.googlevideo.com/videoplayback"} {
		budget := membuffer.NewBudget(1)
		p := newTestYouTube(budget)
		resp := execute(t, p, url, nil, testResponse(input, "application/x-protobuf"))
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || !bytes.Equal(got, input) || budget.Status().Peak != 0 {
			t.Fatal(url, err, budget.Status())
		}
	}
	for _, modify := range []func(*http.Request, *http.Response){func(r *http.Request, s *http.Response) { r.Header.Set("Range", "bytes=0-") }, func(r *http.Request, s *http.Response) { s.StatusCode = 206 }, func(r *http.Request, s *http.Response) { s.Header.Set("Content-Range", "bytes 0-10/11") }, func(r *http.Request, s *http.Response) { r.Method = "HEAD" }, func(r *http.Request, s *http.Response) { s.Header.Set("Content-Encoding", "zstd") }} {
		budget := membuffer.NewBudget(128 << 20)
		p := newTestYouTube(budget)
		r, _ := http.NewRequestWithContext(t.Context(), "POST", "https://youtubei.googleapis.com/youtubei/v1/player", nil)
		response := testResponse(input, "application/x-protobuf")
		modify(r, response)
		ex := &plugin.HTTPExchange{Request: plugin.NewHTTPRequest(r, budget), Flow: testFlow}
		result, err := p.handle(t.Context(), ex, func(_ context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
			return e.NewResponse(response), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		assertPassthrough(t, r.Method, takeResponse(t, result), input)
		if budget.Status().Used != 0 {
			t.Fatal(budget.Status())
		}
	}
}

func TestHTTPReadErrorAndBudgetReplay(t *testing.T) {
	input := ytPlayer(ytPlacement())
	failure := errors.New("read failed")
	for _, limit := range []int64{1, 128 << 20} {
		budget := membuffer.NewBudget(limit)
		p := newTestYouTube(budget)
		response := testResponse(input, "application/x-protobuf")
		response.Body = io.NopCloser(&trailingErrorReader{input, failure})
		resp := execute(t, p, "https://youtubei.googleapis.com/youtubei/v1/player", nil, response)
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !bytes.Equal(got, input) || !errors.Is(err, failure) || resp.Header.Get("ETag") != "old" {
			t.Fatal(got, err)
		}
		if budget.Status().Used != 0 {
			t.Fatal(budget.Status())
		}
	}
}

func TestHTTPAdBreakEncodingAndNoChange(t *testing.T) {
	for _, host := range []string{"youtubei.googleapis.com", "youtubei-att.googleapis.com:443"} {
		for _, encoding := range []string{"identity", "gzip", "deflate", "br"} {
			for _, plain := range []string{`{"adThrottled":false,"adSlots":[{}]}`, `{"adThrottled":true}`, `{"adSlots":[{}]}`, `{"adThrottled":false}x`, `{"adThrottled":false,"adThrottled":true}`} {
				t.Run(host+"/"+encoding+"/"+plain, func(t *testing.T) {
					input := []byte(plain)
					switch encoding {
					case "gzip":
						input = testCompress(t, input, 1)
					case "br":
						input = testCompress(t, input, 2)
					case "deflate":
						var b bytes.Buffer
						writer := zlib.NewWriter(&b)
						if _, err := writer.Write(input); err != nil {
							t.Fatal(err)
						}
						if err := writer.Close(); err != nil {
							t.Fatal(err)
						}
						input = b.Bytes()
					}
					budget := membuffer.NewBudget(128 << 20)
					p := newTestYouTube(budget)
					defer p.keys.Close()
					response := testResponse(input, "application/json; charset=utf-8")
					response.Header.Set("Content-Encoding", encoding)
					response.Header.Set("Content-Length", fmt.Sprint(len(input)))
					response.Header.Set("Digest", "old")
					response.Trailer = http.Header{"Etag": {"old"}, "Digest": {"old"}, "Last-Modified": {"old"}, "Accept-Ranges": {"bytes"}, "X-Test": {"keep"}}
					header, trailer := response.Header.Clone(), response.Trailer.Clone()
					resp := execute(t, p, "https://"+host+"/youtubei/v1/player/ad_break?fixture=1", []byte("request unchanged"), response)
					got, err := io.ReadAll(resp.Body)
					resp.Body.Close()
					if err != nil {
						t.Fatal(err)
					}
					if plain == `{"adThrottled":false,"adSlots":[{}]}` {
						if string(got) != `{"adThrottled":true,"adSlots":[{}]}` || resp.ContentLength != -1 || resp.Trailer.Get("X-Test") != "keep" {
							t.Fatal("incorrect rewrite or length", string(got), resp.ContentLength, resp.Trailer)
						}
						for _, key := range []string{"ETag", "Last-Modified", "Accept-Ranges", "Content-Encoding", "Content-Length", "Digest"} {
							if resp.Header.Get(key) != "" || resp.Trailer.Get(key) != "" {
								t.Fatal("stale metadata remains", key)
							}
						}
					} else if !bytes.Equal(got, input) || resp.ContentLength != int64(len(input)) || !reflect.DeepEqual(resp.Header, header) || !reflect.DeepEqual(resp.Trailer, trailer) {
						t.Fatal("unchanged or invalid response was not replayed verbatim", resp.Header, resp.Trailer)
					}
					if budget.Status().Used != 0 {
						t.Fatal(budget.Status())
					}
					want := notModified
					switch plain {
					case `{"adThrottled":false,"adSlots":[{}]}`:
						want = rewritten
					case `{"adThrottled":false}x`, `{"adThrottled":false,"adThrottled":true}`:
						want = invalidData
					}
					assertOutcomes(t, &p.stats, opAdBreak, map[outcome]uint64{want: 1})
				})
			}
		}
	}
}

func TestHTTPAdBreakBypassWithoutReading(t *testing.T) {
	const url = "https://youtubei.googleapis.com/youtubei/v1/player/ad_break"
	for _, tc := range []struct {
		name   string
		modify func(*http.Request, *http.Response)
	}{
		{"get", func(r *http.Request, s *http.Response) { r.Method = "GET" }},
		{"head", func(r *http.Request, s *http.Response) { r.Method = "HEAD" }},
		{"host", func(r *http.Request, s *http.Response) { r.URL.Host = "www.youtube.com" }},
		{"host_suffix", func(r *http.Request, s *http.Response) { r.URL.Host += ".example.test" }},
		{"port", func(r *http.Request, s *http.Response) { r.URL.Host += ":8443" }},
		{"suffix", func(r *http.Request, s *http.Response) { r.URL.Path += "/extra" }},
		{"escaped_path", func(r *http.Request, s *http.Response) { r.URL.RawPath = "/youtubei/v1/player/ad%5fbreak" }},
		{"http", func(r *http.Request, s *http.Response) { r.URL.Scheme = "http" }},
		{"range", func(r *http.Request, s *http.Response) { r.Header.Set("Range", "bytes=0-") }},
		{"status", func(r *http.Request, s *http.Response) { s.StatusCode = 206 }},
		{"content_range", func(r *http.Request, s *http.Response) { s.Header.Set("Content-Range", "bytes 0-9/10") }},
		{"protobuf", func(r *http.Request, s *http.Response) { s.Header.Set("Content-Type", "application/x-protobuf") }},
		{"unknown_mime", func(r *http.Request, s *http.Response) { s.Header.Set("Content-Type", "text/plain") }},
		{"too_large", func(r *http.Request, s *http.Response) { s.ContentLength = maxBody + 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := []byte(`{"adThrottled":false}`)
			source := &countingReader{r: bytes.NewReader(input)}
			response := testResponse(input, "application/json")
			response.Body = io.NopCloser(source)
			r, err := http.NewRequestWithContext(t.Context(), "POST", url, nil)
			if err != nil {
				t.Fatal(err)
			}
			tc.modify(r, response)
			budget := membuffer.NewBudget(128 << 20)
			p := newTestYouTube(budget)
			defer p.keys.Close()
			ex := &plugin.HTTPExchange{Request: plugin.NewHTTPRequest(r, budget), Flow: testFlow}
			result, err := p.handle(t.Context(), ex, func(_ context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
				return e.NewResponse(response), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			resp := takeResponse(t, result)
			if source.n != 0 || budget.Status().Peak != 0 {
				t.Fatal("bypass read or buffered the body", source.n, budget.Status())
			}
			var want map[outcome]uint64
			switch tc.name {
			case "range", "content_range":
				want = map[outcome]uint64{rangeBypass: 1}
			case "status":
				want = map[outcome]uint64{statusBypass: 1}
			case "protobuf", "unknown_mime":
				want = map[outcome]uint64{unsupportedResponse: 1}
			case "too_large":
				want = map[outcome]uint64{sizeLimit: 1}
			}
			assertOutcomes(t, &p.stats, opAdBreak, want)
			assertPassthrough(t, r.Method, resp, input)
		})
	}
}

func TestHTTPAdBreakFailureReplay(t *testing.T) {
	failure := errors.New("ad_break read failed")
	for _, limit := range []int64{1, 64 << 10, 128 << 20} {
		for _, readErr := range []error{nil, failure} {
			t.Run(fmt.Sprint(limit, "/", readErr), func(t *testing.T) {
				input := []byte(`{"adThrottled":false}`)
				budget := membuffer.NewBudget(limit)
				p := newTestYouTube(budget)
				defer p.keys.Close()
				response := testResponse(input, "application/json")
				response.Body = io.NopCloser(&trailingErrorReader{input, readErr})
				resp := execute(t, p, "https://youtubei.googleapis.com/youtubei/v1/player/ad_break", nil, response)
				got, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				want, etag := string(input), "old"
				if readErr == nil && limit == 128<<20 {
					want, etag = `{"adThrottled":true}`, ""
				}
				if string(got) != want || !errors.Is(err, readErr) || resp.Header.Get("ETag") != etag || budget.Status().Used != 0 {
					t.Fatal("incorrect replay/commit", string(got), err, resp.Header, budget.Status())
				}
				result := budgetExhausted
				if limit > 1 && readErr != nil {
					result = readFailure
				} else if limit == 128<<20 && readErr == nil {
					result = rewritten
				}
				assertOutcomes(t, &p.stats, opAdBreak, map[outcome]uint64{result: 1})
			})
		}
	}
}

func TestKeyMissStartsBoundedRefreshWindow(t *testing.T) {
	now := time.Unix(1000000, 0)
	s := newKeyState()
	defer s.Close()
	c := clientID{id: "192.0.2.1"}
	s.observe(c, observedKey{sha256.Sum256([]byte("old")), testKey, maxKeyTTL}, now)
	for i := range 3 {
		at := now.Add(time.Duration(i) * refreshCooldown)
		s.selectKey(c, []byte("new"), at)
		if !s.shouldRefresh(c, at) {
			t.Fatal("missing new key did not trigger refresh")
		}
	}
	s.selectKey(c, []byte("new"), now.Add(3*refreshCooldown))
	if s.shouldRefresh(c, now.Add(3*refreshCooldown)) {
		t.Fatal("repeated key misses reset refresh rate limiting")
	}
	if !s.shouldRefresh(c, now.Add(refreshWindow)) {
		t.Fatal("refresh window incorrectly reused the old key validity period")
	}
}

func TestKeyCacheIsolationRotationTTLAndRefresh(t *testing.T) {
	now := time.Unix(1000000, 0)
	s := newKeyState()
	c := clientID{id: "192.0.2.1"}
	other := clientID{id: "192.0.2.2"}
	if !s.shouldRefresh(c, now) || s.shouldRefresh(c, now.Add(time.Second)) {
		t.Fatal("refresh was not rate-limited")
	}
	if !s.shouldRefresh(c, now.Add(time.Minute)) || !s.shouldRefresh(c, now.Add(2*time.Minute)) || s.shouldRefresh(c, now.Add(3*time.Minute)) {
		t.Fatal("refresh attempt limit failed")
	}
	id := []byte("key1")
	key := observedKey{sha256.Sum256(id), testKey, 2 * time.Second}
	s.observe(c, key, now)
	if s.shouldRefresh(c, now) {
		t.Fatal("refresh triggered despite a valid key")
	}
	if k, ok := s.selectKey(c, id, now); !ok || k != testKey {
		t.Fatal("key match failed")
	}
	if _, ok := s.selectKey(other, id, now); ok {
		t.Fatal("key leaked across devices")
	}
	id2 := []byte("key2")
	newKey := testKey
	newKey[0]++
	s.observe(c, observedKey{sha256.Sum256(id2), newKey, time.Hour}, now)
	if k, ok := s.selectKey(c, id, now); !ok || k != testKey {
		t.Fatal("old key was lost during rotation")
	}
	if k, ok := s.selectKey(c, id2, now); !ok || k != newKey {
		t.Fatal("new key match failed")
	}
	if _, ok := s.selectKey(c, id, now.Add(3*time.Second)); ok {
		t.Fatal("expired key was used")
	}
	for i := range keyEntries + 20 {
		key.encrypted = sha256.Sum256(fmt.Append(nil, i))
		s.observe(c, key, now)
	}
	if s.keys.Snapshot().Entries > keyEntries || s.keys.Snapshot().Bytes > keyBytes {
		t.Fatal(s.keys.Snapshot())
	}
	s.Close()
}

func TestConfigKeyValidation(t *testing.T) {
	for _, ttl := range []uint64{1, 3600, 1 << 62} {
		key, err := parseConfigKey(configFixture(testKey, []byte("id"), ttl))
		if err != nil || key.key != testKey || key.ttl > maxKeyTTL {
			t.Fatal(key, err)
		}
	}
	for _, data := range [][]byte{configFixture(testKey, []byte("id"), 0), configFixture(testKey, []byte("id"), 1<<63), configFixture(testKey, nil, 1), {0}, ytBytes(1, nil)} {
		if _, err := parseConfigKey(data); err == nil {
			t.Fatal("invalid key was accepted")
		}
	}
}

func TestKeyCacheConcurrent(t *testing.T) {
	s := newKeyState()
	defer s.Close()
	now := time.Now()
	id := []byte("id")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			c := clientID{app: uint8(i)}
			for range 100 {
				s.observe(c, observedKey{sha256.Sum256(id), testKey, time.Hour}, now)
				s.selectKey(c, id, now)
				s.shouldRefresh(c, now)
			}
		})
	}
	wg.Wait()
}

func TestFactoryReloadSharedState(t *testing.T) {
	sections, err := config_parser.Parse("youtube {} ")
	if err != nil {
		t.Fatal(err)
	}
	configured, err := Configure(plugin.Spec{ID: "youtube", Type: "youtube", Config: sections[0]})
	if err != nil {
		t.Fatal(err)
	}
	pool := new(pluginhost.StatePool)
	defer pool.Close()
	services := plugin.RuntimeServices{BodyMemory: membuffer.NewBudget(128 << 20), SharedStates: pool}
	first, err := configured.BuildFunc()(t.Context(), services)
	if err != nil {
		t.Fatal(err)
	}
	second, err := configured.BuildFunc()(t.Context(), services)
	if err != nil {
		t.Fatal(err)
	}
	p, ok := plugin.InstanceState[*youtube](first)
	if !ok {
		t.Fatal("missing first state")
	}
	q, ok := plugin.InstanceState[*youtube](second)
	if !ok {
		t.Fatal("missing second state")
	}
	p.stats.record(opPlayer, rewritten)
	assertOutcomes(t, &p.stats, opPlayer, map[outcome]uint64{rewritten: 1})
	assertOutcomes(t, &q.stats, opPlayer, nil)
	if p.keys != q.keys {
		t.Fatal("reload lost the shared cache")
	}
	c := clientID{app: 1}
	id := []byte("id")
	now := time.Now()
	p.keys.observe(c, observedKey{sha256.Sum256(id), testKey, time.Hour}, now)
	_ = first.Close()
	_ = first.Close()
	if _, ok := q.keys.selectKey(c, id, now); !ok {
		t.Fatal("closing the old instance cleared the new instance's key")
	}
	_ = second.Close()
	if _, err := configured.BuildFunc()(t.Context(), plugin.RuntimeServices{}); err == nil {
		t.Fatal("missing budget was allowed")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := configured.BuildFunc()(ctx, services); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	bad, _ := config_parser.Parse("youtube { mystery: true }")
	if _, err := Configure(plugin.Spec{Config: bad[0]}); err == nil {
		t.Fatal("unknown settings were allowed")
	}
}

func TestHTTPColdStartHeaderRefresh(t *testing.T) {
	p := newTestYouTube(membuffer.NewBudget(128 << 20))
	for i := range 2 {
		r, _ := http.NewRequestWithContext(t.Context(), "POST", "https://youtubei.googleapis.com/youtubei/v1/log_event", strings.NewReader("request"))
		r.Header.Set("X-Youtube-Hot-Hash-Data", "hash")
		r.Header.Set("Authorization", "private fixture")
		req, forward := plugin.NewHostHTTPRequest(r, plugin.HTTPRequestOptions{Budget: p.budget})
		ex := &plugin.HTTPExchange{Request: req, Flow: testFlow}
		resp, err := p.handle(t.Context(), ex, func(_ context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
			if (e.Request.Head.Header.Get("X-Youtube-Hot-Hash-Data") == "") != (i == 0) || e.Request.Head.Header.Get("Authorization") != "private fixture" {
				t.Error("incorrect refresh request headers")
			}
			forwardRequest(t, forward).Body.Close()
			return e.NewResponse(testResponse(nil, "application/x-protobuf")), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		resp.Close()
	}
}

func TestHTTPConfigObservedOnConsumption(t *testing.T) {
	for _, endpoint := range []string{"config", "log_event"} {
		for _, compressed := range []bool{false, true} {
			t.Run(fmt.Sprint(endpoint, "/gzip=", compressed), func(t *testing.T) {
				budget := membuffer.NewBudget(maxWork)
				p := newTestYouTube(budget)
				defer p.keys.Close()
				id := []byte("deferred-config")
				data := configFixture(testKey, id, 3600)
				if compressed {
					data = testCompress(t, data, 1)
				}
				source := &countingReader{r: bytes.NewReader(data)}
				raw := testResponse(data, "application/x-protobuf")
				raw.Body = io.NopCloser(source)
				if compressed {
					raw.Header.Set("Content-Encoding", "gzip")
				}
				r, _ := http.NewRequestWithContext(t.Context(), "POST", "https://youtubei.googleapis.com/youtubei/v1/"+endpoint, nil)
				ex := &plugin.HTTPExchange{Request: plugin.NewHTTPRequest(r, budget), Flow: testFlow}
				client, _ := identify(ex)
				out, err := p.handle(t.Context(), ex, func(_ context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
					return e.NewResponse(raw), nil
				})
				if err != nil {
					t.Fatal(err)
				}
				if source.n != 0 || budget.Status().Peak != 0 || p.keys.keys.Snapshot().Entries != 0 {
					t.Fatal("Wrap consumed configuration eagerly", source.n, budget.Status())
				}
				requestOp, observationOp := opConfigRequest, opConfig
				if endpoint == "log_event" {
					requestOp, observationOp = opLogRequest, opLogEvent
				}
				assertOutcomes(t, &p.stats, requestOp, map[outcome]uint64{observing: 1})
				assertOutcomes(t, &p.stats, observationOp, nil)
				wire := takeResponse(t, out)
				got, err := io.ReadAll(wire.Body)
				wire.Body.Close()
				key, ok := p.keys.selectKey(client, id, time.Now())
				if err != nil || !bytes.Equal(got, data) || !ok || key != testKey || wire.Header.Get("ETag") != "old" || budget.Status().Used != 0 {
					t.Fatal("incorrect observation or replay after consuming configuration", err, ok, budget.Status())
				}
				assertOutcomes(t, &p.stats, observationOp, map[outcome]uint64{keyObserved: 1})
			})
		}
	}
}

func TestHTTPColdUMPAdmission(t *testing.T) {
	for _, tc := range []struct {
		name   string
		modify func(*http.Request, *http.Response)
		stream bool
	}{
		{"missing_request", func(*http.Request, *http.Response) {}, true},
		{"encoded_request", func(r *http.Request, _ *http.Response) { r.Header.Set("Content-Encoding", "gzip") }, true},
		{"multiple_request_encodings", func(r *http.Request, _ *http.Response) {
			r.Header.Set("Content-Encoding", "identity")
			r.Header.Add("Content-Encoding", "gzip")
		}, true},
		{"large_request", func(r *http.Request, _ *http.Response) { r.ContentLength = maxRequest + 1 }, true},
		{"range", func(r *http.Request, _ *http.Response) { r.Header.Set("Range", "bytes=0-") }, false},
		{"status", func(_ *http.Request, r *http.Response) { r.StatusCode = 206 }, false},
		{"content_range", func(_ *http.Request, r *http.Response) { r.Header.Set("Content-Range", "bytes 0-2/3") }, false},
		{"mime", func(_ *http.Request, r *http.Response) { r.Header.Set("Content-Type", "video/mp4") }, false},
		{"encoding", func(_ *http.Request, r *http.Response) { r.Header.Set("Content-Encoding", "gzip") }, false},
		{"multiple_response_encodings", func(_ *http.Request, r *http.Response) {
			r.Header.Set("Content-Encoding", "identity")
			r.Header.Add("Content-Encoding", "br")
		}, false},
		{"path", func(r *http.Request, _ *http.Response) { r.URL.Path = "/initplayback/extra" }, false},
	} {
		for _, flow := range []plugin.Flow{testFlow, {}} {
			t.Run(fmt.Sprint(tc.name, "/identified=", flow.Source.IsValid()), func(t *testing.T) {
				budget := membuffer.NewBudget(maxWork)
				p := newTestYouTube(budget)
				defer p.keys.Close()
				r, _ := http.NewRequestWithContext(t.Context(), "POST", "https://rr1.googlevideo.com/initplayback", nil)
				data := frame(21, []byte("media"))
				raw := testResponse(data, "application/vnd.yt-ump")
				source := &countingReader{r: bytes.NewReader(data)}
				raw.Body = io.NopCloser(source)
				tc.modify(r, raw)
				ex := &plugin.HTTPExchange{Request: plugin.NewHTTPRequest(r, budget), Flow: flow}
				out, err := p.handle(t.Context(), ex, func(_ context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
					return e.NewResponse(raw), nil
				})
				if err != nil {
					t.Fatal(err)
				}
				if (out.Delivery() == plugin.DeliveryStreaming) != tc.stream || source.n != 0 || budget.Status().Peak != 0 {
					t.Fatal("incorrect cold-bypass admission or pre-read", out.Delivery(), source.n, budget.Status())
				}
				result := requestUnavailable
				if !flow.Source.IsValid() {
					result = clientUnidentified
				} else if tc.name == "encoded_request" || tc.name == "multiple_request_encodings" {
					result = unsupportedEncoding
				}
				switch tc.name {
				case "range", "content_range":
					result = rangeBypass
				case "status":
					result = statusBypass
				case "mime":
					result = unsupportedResponse
				case "encoding", "multiple_response_encodings":
					result = unsupportedEncoding
				}
				want := map[outcome]uint64{result: 1}
				if tc.name == "path" {
					want = nil
				}
				assertOutcomes(t, &p.stats, opInitPlayback, want)
				assertOutcomes(t, &p.stats, opUMP, nil)
				wire := takeResponse(t, out)
				got, err := io.ReadAll(wire.Body)
				wire.Body.Close()
				if err != nil || !bytes.Equal(got, data) || wire.ContentLength != int64(len(data)) || wire.Header.Get("ETag") != "old" {
					t.Fatal("cold bypass changed the representation", err, wire.Header)
				}
			})
		}
	}
}

func TestUMPFirstMediaEventRequiresPayload(t *testing.T) {
	for _, typ := range []uint32{21, 55} {
		for _, payload := range [][]byte{nil, []byte("media")} {
			t.Run(fmt.Sprint(typ, "/", len(payload)), func(t *testing.T) {
				logger, hook := logtest.NewNullLogger()
				logger.SetLevel(logrus.DebugLevel)
				budget := membuffer.NewBudget(maxWork)
				body := newUMPBody(t.Context(), io.NopCloser(bytes.NewReader(frame(typ, payload))), budget, testKey)
				body.observation = &protocolObservation{logger: logrus.NewEntry(logger)}
				defer body.Close()
				var dst [32]byte
				if n, err := body.Read(dst[:]); n != 2 || err != nil || len(hook.AllEntries()) != 0 {
					t.Fatal("media frame header was incorrectly recorded as payload", n, err)
				}
				if _, err := io.Copy(io.Discard, body); err != nil {
					t.Fatal(err)
				}
				want := 0
				if typ == 21 && len(payload) > 0 {
					want = 1
				}
				if len(hook.AllEntries()) != want {
					t.Fatal("first-media event is missing or duplicated", hook.AllEntries())
				}
			})
		}
	}
}

func TestHTTPProtocolStages(t *testing.T) {
	registry := prometheus.NewRegistry()
	logger, hook := logtest.NewNullLogger()
	logger.SetLevel(logrus.DebugLevel)
	configured, err := Configure(plugin.Spec{Config: &config_parser.Section{Name: "youtube"}})
	if err != nil {
		t.Fatal(err)
	}
	instance, err := configured.BuildFunc()(t.Context(), plugin.RuntimeServices{BodyMemory: membuffer.NewBudget(maxWork), Metrics: registry, Logger: logrus.NewEntry(logger)})
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(instance.Metrics); err != nil {
		_ = instance.Close()
		t.Fatal(err)
	}
	p, ok := plugin.InstanceState[*youtube](instance)
	if !ok {
		t.Fatal("missing youtube state")
	}
	defer instance.Close()
	for _, encoding := range []string{"identity", "zstd"} {
		raw := testResponse(ytPlayer(ytPlacement()), "application/x-protobuf")
		raw.Header.Set("Content-Encoding", encoding)
		wire := execute(t, p, "https://youtubei.googleapis.com/youtubei/v1/player", nil, raw)
		io.Copy(io.Discard, wire.Body)
		wire.Body.Close()
	}
	id := []byte("metrics-key")
	r, _ := http.NewRequest("POST", "https://rr1.googlevideo.com/initplayback", nil)
	client, _ := identify(&plugin.HTTPExchange{Request: plugin.NewHTTPRequest(r, p.budget), Flow: testFlow})
	p.keys.observe(client, observedKey{sha256.Sum256(id), testKey, time.Hour}, time.Now())
	for _, authenticated := range []bool{false, true} {
		h, d, _ := testOnesie(t, 25, 1, true)
		if !authenticated {
			d = []byte{0xff}
		}
		wire := execute(t, p, r.URL.String(), ytBytes(3, ytBytes(5, id)), testResponse(ytJoin(frame(10, h), frame(11, d), frame(21, []byte("media"))), "application/vnd.yt-ump"))
		io.Copy(io.Discard, wire.Body)
		wire.Body.Close()
	}
	counts := make(map[string]uint64)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == "protocol_stage_duration_seconds" {
			for _, metric := range family.Metric {
				counts[metric.Label[0].GetValue()] = metric.Histogram.GetSampleCount()
			}
		}
	}
	want := map[string]uint64{"memory_transform": 1, "ump_control_buffer": 2, "ump_control_transform": 2}
	if !reflect.DeepEqual(counts, want) {
		t.Fatal("protocol stages are duplicated, missing, or include host measurements", counts)
	}
	before := len(hook.AllEntries())
	wire := execute(t, p, r.URL.String(), ytBytes(3, ytBytes(5, []byte("unknown"))), testResponse(frame(21, []byte("media")), "application/vnd.yt-ump"))
	io.Copy(io.Discard, wire.Body)
	wire.Body.Close()
	if len(hook.AllEntries()) != before || p.budget.Status().Used != 0 {
		t.Fatal("cold bypass fabricated protocol events or leaked budget", p.budget.Status())
	}
}

func BenchmarkHTTPUnmatched(b *testing.B) {
	p := newTestYouTube(membuffer.NewBudget(128 << 20))
	r, _ := http.NewRequest("GET", "https://rr1.googlevideo.com/videoplayback", nil)
	response := plugin.NewHTTPResponse(testResponse(nil, "video/mp4"), p.budget)
	defer response.Close()
	e := &plugin.HTTPExchange{Request: plugin.NewHTTPRequest(r, p.budget), Flow: testFlow}
	next := func(context.Context, *plugin.HTTPExchange) (*plugin.HTTPResponse, error) { return response, nil }
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := p.handle(ctx, e, next); err != nil {
			b.Fatal(err)
		}
	}
}
