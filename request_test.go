// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

func TestHTTPInitObservationKeySelection(t *testing.T) {
	for _, mode := range []string{"hot", "cold", "malformed", "budget", "encoded"} {
		t.Run(mode, func(t *testing.T) {
			id := []byte("observed-key")
			input := ytBytes(3, ytBytes(5, id))
			if mode == "malformed" {
				input = []byte{0xff}
			}
			limit := int64(maxWork)
			if mode == "budget" {
				limit = 1
			}
			p := newTestYouTube(membuffer.NewBudget(limit))
			defer p.keys.Close()
			r, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://rr1.googlevideo.com/initplayback", bytes.NewReader(input))
			if mode == "encoded" {
				r.Header.Set("Content-Encoding", "gzip")
			}
			req, forward := plugin.NewHostHTTPRequest(r, plugin.HTTPRequestOptions{Budget: p.budget})
			ex := &plugin.HTTPExchange{Request: req, Flow: testFlow}
			client, _ := identify(ex)
			if mode != "cold" {
				p.keys.observe(client, observedKey{sha256.Sum256(id), testKey, time.Hour}, time.Now())
			}
			next := func(_ context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
				wire := forwardRequest(t, forward)
				defer wire.Body.Close()
				got := make([]byte, len(input))
				if _, err := io.ReadFull(wire.Body, got); err != nil || !bytes.Equal(got, input) {
					t.Fatal("upload bytes changed", err)
				}
				return e.NewResponse(testResponse(frame(21, []byte("media")), "application/vnd.yt-ump")), nil
			}
			out, err := p.handle(t.Context(), ex, next)
			if err != nil {
				t.Fatal(err)
			}
			if out.Delivery() != plugin.DeliveryStreaming || (out.Head.Header.Get("ETag") == "") != (mode == "hot") {
				t.Fatal("incorrect key selection or delivery policy", out.Delivery(), out.Head.Header)
			}
			want := map[string]outcome{"hot": streaming, "cold": keyMissing, "malformed": requestUnavailable, "budget": requestUnavailable, "encoded": unsupportedEncoding}[mode]
			assertOutcomes(t, &p.stats, opInitPlayback, map[outcome]uint64{want: 1})
			assertOutcomes(t, &p.stats, opUMP, nil)
			wire := takeResponse(t, out)
			got, err := io.ReadAll(wire.Body)
			wire.Body.Close()
			if err != nil || !bytes.Equal(got, frame(21, []byte("media"))) || p.budget.Status().Used != 0 {
				t.Fatal("incorrect media or budget state", err, p.budget.Status())
			}
		})
	}
}

func TestHTTPInitEarlyResponseOrErrorKeepsUpload(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "response", true: "error"}[fail], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				input := ytBytes(3, ytBytes(5, []byte("key")))
				source := newLatencyPipe(t, input[:len(input)-1], input[len(input)-1:])
				r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://rr1.googlevideo.com/initplayback", source.body)
				if err != nil {
					t.Fatal(err)
				}
				r.ContentLength = -1
				p := newTestYouTube(membuffer.NewBudget(maxWork))
				defer p.keys.Close()
				var wg sync.WaitGroup
				var got []byte
				var readErr error
				readDone := make(chan struct{})
				failure := errors.New("early upstream failure")
				req, forward := plugin.NewHostHTTPRequest(r, plugin.HTTPRequestOptions{Budget: p.budget})
				next := func(_ context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
					wire := forwardRequest(t, forward)
					wg.Go(func() {
						defer close(readDone)
						defer wire.Body.Close()
						got, readErr = io.ReadAll(wire.Body)
					})
					latencyEvent(t, source.written[0], true, "upstream is reading the request")
					if fail {
						return nil, failure
					}
					return e.NewResponse(testResponse([]byte("original"), "application/vnd.yt-ump")), nil
				}
				t.Cleanup(func() { source.close(); wg.Wait() })
				out, err := p.handle(t.Context(), &plugin.HTTPExchange{Request: req, Flow: testFlow}, next)
				if fail {
					if !errors.Is(err, failure) || out != nil {
						t.Fatal("early error was not propagated", err)
					}
				} else {
					if err != nil || out.Head.Header.Get("ETag") != "old" || out.Delivery() != plugin.DeliveryStreaming {
						t.Fatal("early response was blocked or rewritten", err)
					}
					defer out.Close()
				}
				if p.budget.Status().Used != 0 {
					t.Fatal("early return did not release observation memory")
				}
				latencyEvent(t, readDone, false, "early return does not close a source still uploading")
				close(source.gates[0])
				latencyEvent(t, source.written[1], true, "tail continues uploading")
				close(source.gates[1])
				latencyEvent(t, readDone, true, "request read exits")
				if readErr != nil || !bytes.Equal(got, input) || p.budget.Status().Used != 0 {
					t.Fatal("early return disrupted the upload or reacquired budget", readErr, p.budget.Status())
				}
				want := requestUnavailable
				if fail {
					want = upstreamFailure
				}
				assertOutcomes(t, &p.stats, opInitPlayback, map[outcome]uint64{want: 1})
			})
		})
	}
}
