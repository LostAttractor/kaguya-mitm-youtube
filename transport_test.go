// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

func TestEncryptedPlaybackOverHTTP2AndHTTP3(t *testing.T) {
	const host = "rr1.googlevideo.com"
	const url = "https://" + host + "/initplayback"
	for _, proto := range []int{2, 3} {
		t.Run(fmt.Sprintf("h%d", proto), func(t *testing.T) {
			budget := membuffer.NewBudget(128 << 20)
			p := newTestYouTube(budget)
			id := []byte("transport key")
			r, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, url, nil)
			clientID, _ := identify(&plugin.HTTPExchange{Request: plugin.NewHTTPRequest(r, budget), Flow: testFlow})
			p.keys.observe(clientID, observedKey{sha256.Sum256(id), testKey, time.Hour}, time.Now())
			h, d, want := testOnesie(t, 25, 1, true)
			upstream := ytJoin(frame(10, h), frame(11, d), frame(21, []byte("media")))
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				business := r.Clone(r.Context())
				business.URL.Scheme = "https"
				business.URL.Host = host
				req, forward := plugin.NewHostHTTPRequest(business, plugin.HTTPRequestOptions{Budget: budget})
				ex := &plugin.HTTPExchange{Request: req, Flow: testFlow}
				result, err := p.handle(r.Context(), ex, func(_ context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
					wire, err := forward()
					if err != nil {
						return nil, err
					}
					_, err = io.Copy(io.Discard, wire.Body)
					wire.Body.Close()
					if err != nil {
						return nil, err
					}
					return e.NewResponse(testResponse(upstream, "application/vnd.yt-ump")), nil
				})
				var response *http.Response
				if err == nil {
					response, _, err = plugin.TakeHTTPResponse(result)
				}
				if err != nil {
					t.Error(err)
					http.Error(w, "fixture failed", http.StatusInternalServerError)
					return
				}
				defer response.Body.Close()
				for key, values := range response.Header {
					for _, v := range values {
						w.Header().Add(key, v)
					}
				}
				w.WriteHeader(response.StatusCode)
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Error(err)
				}
				if _, err = io.Copy(w, response.Body); err != nil {
					t.Error(err)
				}
			})
			a, roots := latencyAuthority(t)
			client := latencyClient(t, proto, host, a, roots, nil, handler, new(latencyConnections))
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(ytBytes(3, ytBytes(5, id))))
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if response.ProtoMajor != proto {
				t.Fatalf("protocol = %s, want H%d", response.Proto, proto)
			}
			parts := frames(t, got)
			if len(parts) != 3 || !bytes.Equal(decryptedPart(t, 25, 1, parts[0].data, parts[1].data), want) || string(parts[2].data) != "media" {
				t.Fatal("incorrect rewrite result over transport")
			}
			if response.Header.Get("ETag") != "" || response.Header.Get("Content-Length") != "" {
				t.Fatal(response.Header)
			}
			if budget.Status().Used != 0 {
				t.Fatal(budget.Status())
			}
		})
	}
}
