// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

type latencyPipe struct {
	body    *io.PipeReader
	gates   []chan struct{}
	written []chan struct{}
	close   func()
}

func newLatencyPipe(t *testing.T, chunks ...[]byte) *latencyPipe {
	t.Helper()
	r, w := io.Pipe()
	p := &latencyPipe{body: r}
	for range chunks {
		p.gates = append(p.gates, make(chan struct{}))
		p.written = append(p.written, make(chan struct{}))
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	p.close = sync.OnceFunc(func() {
		close(stop)
		r.Close()
		w.Close()
		wg.Wait()
	})
	t.Cleanup(p.close)
	wg.Go(func() {
		defer w.Close()
		for i, chunk := range chunks {
			if _, err := w.Write(chunk); err != nil {
				select {
				case <-stop:
				default:
					t.Errorf("failed to write chunk %d: %v", i, err)
				}
				return
			}
			close(p.written[i])
			select {
			case <-p.gates[i]:
			case <-stop:
				return
			}
		}
	})
	return p
}

func waitLatency(ch <-chan struct{}, name string) error {
	select {
	case <-ch:
		return nil
	case <-time.After(3 * time.Second):
		return fmt.Errorf("timed out waiting for %s", name)
	}
}

func awaitLatency(t testing.TB, ch <-chan struct{}, name string) {
	t.Helper()
	if err := waitLatency(ch, name); err != nil {
		t.Fatal(err)
	}
}

func latencyEvent(t *testing.T, event <-chan struct{}, want bool, name string) {
	t.Helper()
	synctest.Wait()
	got := false
	select {
	case <-event:
		got = true
	default:
	}
	if got != want {
		t.Fatalf("event %s: occurred=%v, want=%v", name, got, want)
	}
}

func TestLatencyInitPlaybackRequestTail(t *testing.T) {
	for _, mode := range []string{"baseline", "unmatched-path", "matched-cold-key", "matched-warm-key"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				id := []byte("latency-key")
				input := ytBytes(3, ytBytes(5, id))
				source := newLatencyPipe(t, input[:len(input)-1], input[len(input)-1:])
				r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://rr1.googlevideo.com/initplayback", source.body)
				if err != nil {
					t.Fatal(err)
				}
				r.ContentLength = int64(len(input))
				if mode == "unmatched-path" {
					r.URL.Path = "/videoplayback"
				}
				budget := membuffer.NewBudget(maxWork)
				p := newTestYouTube(budget)
				req, forward := plugin.NewHostHTTPRequest(r, plugin.HTTPRequestOptions{Budget: budget})
				ex := &plugin.HTTPExchange{Request: req, Flow: testFlow}
				if mode == "matched-warm-key" {
					client, ok := identify(ex)
					if !ok {
						t.Fatal("fixture could not identify the client")
					}
					p.keys.observe(client, observedKey{sha256.Sum256(id), testKey, time.Hour}, time.Now())
				}
				response := plugin.NewHTTPResponse(testResponse(nil, "application/vnd.yt-ump"), budget)
				entered, done := make(chan struct{}), make(chan struct{})
				var wg sync.WaitGroup
				t.Cleanup(func() {
					source.close()
					wg.Wait()
					r.Body.Close()
					response.Close()
					p.keys.Close()
					if budget.Status().Used != 0 {
						t.Error("budget was not released after request cleanup", budget.Status())
					}
				})
				next := plugin.HTTPHandler(func(_ context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
					close(entered)
					wire := forwardRequest(t, forward)
					defer wire.Body.Close()
					got, err := io.ReadAll(wire.Body)
					if err != nil || !bytes.Equal(got, input) {
						t.Errorf("request replay was incomplete: %v", err)
					}
					return response, err
				})
				handler := next
				if mode != "baseline" {
					handler = func(ctx context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
						return p.handle(ctx, e, next)
					}
				}
				wg.Go(func() {
					defer close(done)
					if _, err := handler(t.Context(), ex); err != nil {
						t.Error(err)
					}
				})
				latencyEvent(t, source.written[0], true, "request prefix consumed")
				latencyEvent(t, entered, true, "next entered before request tail release")
				close(source.gates[0])
				latencyEvent(t, source.written[1], true, "all Content-Length bytes consumed")
				latencyEvent(t, entered, true, "next entered before request EOF release")
				latencyEvent(t, done, false, "processing completed before request EOF release")
				close(source.gates[1])
				latencyEvent(t, entered, true, "next entered after request EOF")
				latencyEvent(t, done, true, "processing completed after request EOF")
				t.Log("Wait boundary: next is entered before reading the request body; neither cold nor warm keys may wait for the request tail or EOF first. This describes local causality only, not root causes in real apps.")
			})
		})
	}
}

func TestLatencyPlayerResponseTail(t *testing.T) {
	for _, wrapped := range []bool{false, true} {
		t.Run(fmt.Sprintf("plugin=%v", wrapped), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				input := ytPlayer()
				source := newLatencyPipe(t, input[:len(input)-1], input[len(input)-1:])
				raw := testResponse(input, "application/x-protobuf")
				raw.Body = source.body
				r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://youtubei.googleapis.com/youtubei/v1/player", nil)
				if err != nil {
					t.Fatal(err)
				}
				budget := membuffer.NewBudget(maxWork)
				p := newTestYouTube(budget)
				response := plugin.NewHTTPResponse(raw, budget)
				returned, done := make(chan struct{}), make(chan struct{})
				var wg sync.WaitGroup
				t.Cleanup(func() {
					source.close()
					wg.Wait()
					response.Close()
					p.keys.Close()
					if budget.Status().Used != 0 {
						t.Error("budget was not released after response cleanup", budget.Status())
					}
				})
				base := plugin.HTTPHandler(func(context.Context, *plugin.HTTPExchange) (*plugin.HTTPResponse, error) { return response, nil })
				handler := base
				if wrapped {
					handler = func(ctx context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
						return p.handle(ctx, e, base)
					}
				}
				wg.Go(func() {
					defer close(done)
					out, err := handler(t.Context(), &plugin.HTTPExchange{Request: plugin.NewHTTPRequest(r, budget), Flow: testFlow})
					if err != nil {
						t.Error(err)
						return
					}
					close(returned)
					wire := takeResponse(t, out)
					defer wire.Body.Close()
					got, err := io.ReadAll(wire.Body)
					if err != nil || !bytes.Equal(got, input) || wire.Header.Get("ETag") != "old" {
						t.Errorf("ad-free response was not replayed verbatim: %v", err)
					}
				})
				latencyEvent(t, source.written[0], true, "response prefix consumed")
				latencyEvent(t, returned, !wrapped, "response object returned before response tail release")
				close(source.gates[0])
				latencyEvent(t, source.written[1], true, "all response bytes consumed")
				latencyEvent(t, returned, !wrapped, "response object returned before response EOF release")
				latencyEvent(t, done, false, "body read completed before response EOF release")
				close(source.gates[1])
				latencyEvent(t, returned, true, "response object returned after response EOF")
				latencyEvent(t, done, true, "body read completed after response EOF")
				t.Logf("Wait boundary: response object return, not completed body consumption; response returned before EOF in this case=%v; a matching ad-free player response still waits for the full body and EOF inside Wrap, while the baseline can return earlier.", !wrapped)
			})
		})
	}
}

func TestLatencyUMPControlAndMediaTail(t *testing.T) {
	for _, ads := range []bool{false, true} {
		for _, wrapped := range []bool{false, true} {
			t.Run(fmt.Sprintf("ads=%v/plugin=%v", ads, wrapped), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h, d, want := testOnesie(t, 25, 1, ads)
					control := ytJoin(frame(10, h), frame(11, d))
					media := []byte("first-media-and-tail")
					mediaFrame := frame(21, media)
					split := len(mediaFrame) - len(media) + 1
					source := newLatencyPipe(t, control[:len(control)-1], ytJoin(control[len(control)-1:], mediaFrame[:split]), mediaFrame[split:])
					budget := membuffer.NewBudget(maxWork)
					var body io.ReadCloser = source.body
					logger, hook := logtest.NewNullLogger()
					logger.SetLevel(logrus.DebugLevel)
					if wrapped {
						ump := newUMPBody(t.Context(), body, budget, testKey)
						ump.observation = &protocolObservation{logger: logrus.NewEntry(logger)}
						body = ump
					}
					prefix, firstMedia, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
					var parts []testFrame
					var wg sync.WaitGroup
					t.Cleanup(func() {
						source.close()
						wg.Wait()
						body.Close()
						if budget.Status().Used != 0 {
							t.Error("budget was not released after UMP cleanup", budget.Status())
						}
					})
					wg.Go(func() {
						defer close(done)
						var first [1]byte
						if _, err := io.ReadFull(body, first[:]); err != nil {
							t.Error(err)
							return
						}
						close(prefix)
						r := io.MultiReader(bytes.NewReader(first[:]), body)
						for range 2 {
							var raw [10]byte
							_, typ, size, err := readUMPHeader(r, &raw)
							if err != nil {
								t.Error(err)
								return
							}
							data := make([]byte, size)
							if _, err := io.ReadFull(r, data); err != nil {
								t.Error(err)
								return
							}
							parts = append(parts, testFrame{typ, data})
						}
						var raw [10]byte
						_, typ, size, err := readUMPHeader(r, &raw)
						if err != nil || typ != 21 || int(size) != len(media) {
							t.Errorf("incorrect media frame header: %d/%d, %v", typ, size, err)
							return
						}
						if _, err := io.ReadFull(r, first[:]); err != nil {
							t.Error(err)
							return
						}
						if first[0] != media[0] {
							t.Error("first media payload does not match")
							return
						}
						close(firstMedia)
						tail, err := io.ReadAll(r)
						if err != nil || !bytes.Equal(tail, media[1:]) {
							t.Errorf("media tail was changed: %v", err)
						}
					})
					latencyEvent(t, source.written[0], true, "control data prefix consumed")
					latencyEvent(t, prefix, !wrapped, "first byte delivered before control data tail release")
					latencyEvent(t, firstMedia, false, "media delivered before control data tail release")
					if len(hook.AllEntries()) != 0 {
						t.Fatal("stage completion was recorded or transform started before the control tail")
					}
					close(source.gates[0])
					latencyEvent(t, source.written[1], true, "complete control pair and first media payload consumed")
					latencyEvent(t, prefix, true, "control prefix delivered after control pair completion")
					latencyEvent(t, firstMedia, true, "media payload delivered before media tail and EOF release")
					if wrapped {
						entries := hook.AllEntries()
						if len(entries) != 4 || entries[0].Data["stage"] != "ump_control_buffer" || entries[1].Data["event"] != "ump_control_complete" || entries[2].Data["stage"] != "ump_control_transform" || entries[3].Data["event"] != "ump_first_media_payload" {
							t.Fatal("incorrect protocol observation boundaries", entries)
						}
					}
					latencyEvent(t, done, false, "completed before media tail release")
					close(source.gates[1])
					latencyEvent(t, source.written[2], true, "media tail consumed")
					latencyEvent(t, done, false, "completed before media EOF release")
					close(source.gates[2])
					latencyEvent(t, done, true, "completed after media EOF")
					if len(parts) != 2 || parts[0].typ != 10 || parts[1].typ != 11 {
						t.Fatal("control frames are incomplete")
					}
					if wrapped && ads {
						if !bytes.Equal(decryptedPart(t, 25, 1, parts[0].data, parts[1].data), want) {
							t.Fatal("warm-key path did not remove ads correctly")
						}
					} else if !bytes.Equal(parts[0].data, h) || !bytes.Equal(parts[1].data, d) {
						t.Fatal("direct stream or unchanged control pair was not delivered verbatim")
					}
					t.Logf("Wait boundary: first control byte and first media payload are observed separately; control prefix delivered before the control data tail in this case=%v, ads=%v; both warm-key rewrite and unchanged paths in newUMPBody wait for the complete control pair, while a direct stream does not; both can deliver the first media payload without waiting for the media tail or EOF.", !wrapped, ads)
				})
			})
		}
	}
}

func latencyOnesie(t testing.TB, size int, ads, compressible bool) (header, data, clean []byte, plainSize int) {
	t.Helper()
	rng := rand.New(rand.NewPCG(1, 2))
	padding := make([]byte, size)
	for i := range padding {
		if compressible {
			padding[i] = "synthetic playback metadata;"[i%len("synthetic playback metadata;")]
		} else {
			padding[i] = byte(rng.Uint32())
		}
	}
	keep := ytBytes(99, padding)
	player := ytPlayer(keep)
	clean = ytBytes(4, ytBytes(2, player))
	if ads {
		player = ytPlayer(keep, ytPlacement(), ytSlot())
	}
	plain := ytBytes(4, ytBytes(2, player))
	ct, iv, sig := testEncrypt(t, testCompress(t, plain, 1))
	return ytUint(1, 25), ytJoin(ytBytes(1, ct), ytBytes(2, sig), ytBytes(3, iv), ytUint(4, 1)), clean, len(plain)
}

func BenchmarkOnesieSize(b *testing.B) {
	for _, size := range []int{64 << 10, 512 << 10, 2 << 20} {
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			h, d, want, plainSize := latencyOnesie(b, size, true, false)
			w := ytWorkspace(b, maxWork)
			outH, outD, changed, err := rewriteOnesie(h, d, testKey, w)
			if err != nil || !changed || !bytes.Equal(decryptedPart(b, 25, 1, outH, outD), want) {
				b.Fatal("size fixture could not be rewritten correctly", err)
			}
			w.close()
			b.SetBytes(int64(plainSize))
			b.ReportAllocs()
			for b.Loop() {
				_, _, changed, err := rewriteOnesie(h, d, testKey, w)
				w.close()
				if err != nil || !changed {
					b.Fatal("rewrite failed", err)
				}
			}
			b.ReportMetric(float64(plainSize), "plain-B")
			b.ReportMetric(float64(len(frame(10, h))+len(frame(11, d))), "wire-B")
			if w.budget.Status().Used != 0 {
				b.Fatal("budget was not released after the benchmark", w.budget.Status())
			}
		})
	}
}
