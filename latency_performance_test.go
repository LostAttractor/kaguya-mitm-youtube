// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

func latencySample(f *latencyExchange) *latencyExchange {
	return &latencyExchange{
		header: f.header, data: f.data, clean: f.clean, control: f.control,
		media: f.media, mediaSize: f.mediaSize, raw: f.raw, knownLength: f.knownLength,
		blocked: make(chan struct{}), upstreamEntered: make(chan struct{}),
		upstreamDone: make(chan struct{}), mediaRead: make(chan struct{}),
	}
}

func latencyLargeControl(t testing.TB, size int, ads, compressible bool) (*latencyExchange, int) {
	t.Helper()
	h, d, clean, plainSize := latencyOnesie(t, size, ads, compressible)
	return &latencyExchange{
		header: h, data: d, clean: clean, control: ytJoin(frame(10, h), frame(11, d)),
		knownLength: true, media: []byte("media"), mediaSize: len("media"),
	}, plainSize
}

func (n *latencyNetwork) warm(t testing.TB) {
	t.Helper()
	response, err := n.client.Get("https://rr1.googlevideo.com/videoplayback")
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != http.StatusOK || response.ProtoMajor != n.proto {
		t.Fatalf("connection warm-up: status=%d protocol=%s err=%v", response.StatusCode, response.Proto, err)
	}
}

func (n *latencyNetwork) assertIdle(t testing.TB) {
	t.Helper()
	awaitLatencyBudget(t, n.budget)
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.exchanges) != 0 {
		t.Fatalf("retained exchanges: %d", len(n.exchanges))
	}
	if n.connections.downstream.Load() != 1 || n.connections.upstream.Load() != 1 {
		t.Fatalf("connection reuse: downstream=%d upstream=%d", n.connections.downstream.Load(), n.connections.upstream.Load())
	}
}

type latencyResult struct {
	control, media, end time.Duration
	parts               [2][]byte
	length              int64
	etag, connection    string
}

type latencySink struct {
	pattern []byte
	written int64
}

func (s *latencySink) Write(p []byte) (int, error) {
	n := len(p)
	for len(s.pattern) != 0 && len(p) != 0 {
		offset := int(s.written % int64(len(s.pattern)))
		count := min(len(p), len(s.pattern)-offset)
		if !bytes.Equal(p[:count], s.pattern[offset:offset+count]) {
			return n - len(p), fmt.Errorf("media changed at offset %d", s.written)
		}
		s.written += int64(count)
		p = p[count:]
	}
	if len(s.pattern) == 0 {
		s.written += int64(n)
	}
	return n, nil
}

// consume excludes decryption assertions and budget polling from measured work.
func (n *latencyNetwork) consume(r *http.Request, x *latencyExchange, scratch []byte, verify bool) (result latencyResult, err error) {
	untrack := n.track(r, x)
	defer untrack()
	response, err := n.client.Do(r)
	if err != nil {
		return result, err
	}
	defer response.Body.Close()
	if x.responseReady != nil {
		x.responseReady <- response
	}
	if response.StatusCode != http.StatusOK || response.ProtoMajor != n.proto {
		return result, fmt.Errorf("response: %s %s", response.Status, response.Proto)
	}
	result.length, result.etag = response.ContentLength, response.Header.Get("ETag")
	x.mu.Lock()
	result.connection = x.connection
	x.mu.Unlock()
	if !x.raw {
		for i := range result.parts {
			var raw [10]byte
			_, typ, size, err := readUMPHeader(response.Body, &raw)
			if err != nil || typ != uint32(10+i) || size > maxBody {
				return result, fmt.Errorf("control frame %d: type=%d size=%d err=%v", i, typ, size, err)
			}
			if verify {
				result.parts[i] = make([]byte, size)
				if _, err := io.ReadFull(response.Body, result.parts[i]); err != nil {
					return result, err
				}
			} else {
				sink := latencySink{}
				count, err := io.CopyBuffer(&sink, io.LimitReader(response.Body, int64(size)), scratch)
				if err != nil || count != int64(size) {
					return result, fmt.Errorf("control payload: bytes=%d want=%d err=%v", count, size, err)
				}
			}
		}
		result.control = time.Since(x.start)
		var raw [10]byte
		_, typ, size, err := readUMPHeader(response.Body, &raw)
		if err != nil || typ != 21 || int(size) != x.mediaSize {
			return result, fmt.Errorf("media frame: type=%d size=%d err=%v", typ, size, err)
		}
	}
	if _, err := io.ReadFull(response.Body, scratch[:1]); err != nil {
		return result, err
	}
	result.media = time.Since(x.start)
	sink := latencySink{}
	if verify {
		sink.pattern = x.media
	}
	if _, err := sink.Write(scratch[:1]); err != nil {
		return result, err
	}
	close(x.mediaRead)
	if x.consumerGate != nil {
		select {
		case <-x.consumerGate:
		case <-r.Context().Done():
			return result, r.Context().Err()
		}
	}
	_, err = io.CopyBuffer(&sink, response.Body, scratch)
	result.end = time.Since(x.start)
	if err != nil {
		return result, err
	}
	if sink.written != int64(x.mediaSize) {
		return result, fmt.Errorf("media length=%d want=%d", sink.written, x.mediaSize)
	}
	return result, nil
}

func (n *latencyNetwork) validate(t testing.TB, x *latencyExchange, result latencyResult) {
	t.Helper()
	awaitLatency(t, x.upstreamDone, "upstream completion")
	if x.raw {
		return
	}
	if n.mode == "hot" {
		if !bytes.Equal(decryptedPart(t, 25, 1, result.parts[0], result.parts[1]), x.clean) {
			t.Fatal("large control rewrite changed preserved fields")
		}
		if result.etag != "" || result.length != -1 {
			t.Fatal("transformed response retained original metadata", result.etag, result.length)
		}
	} else if !bytes.Equal(result.parts[0], x.header) || !bytes.Equal(result.parts[1], x.data) {
		t.Fatal("bypass or unchanged control was not preserved")
	}
}

func TestLatencyLargeControl(t *testing.T) {
	for _, proto := range []int{2, 3} {
		for _, mode := range []string{"direct", "host", "cold", "hot", "hot-noads"} {
			t.Run(fmt.Sprintf("H%d/%s", proto, mode), func(t *testing.T) {
				n := newLatencyNetwork(t, proto, mode)
				n.warm(t)
				fixture, _ := latencyLargeControl(t, 512<<10, mode != "hot-noads", false)
				x := latencySample(fixture)
				result, err := n.consume(n.request(t, t.Context()), x, make([]byte, 32<<10), true)
				if err != nil {
					t.Fatal(err)
				}
				n.validate(t, x, result)
				n.assertIdle(t)
			})
		}
	}
}

func TestLatencyConcurrentStreams(t *testing.T) {
	for _, proto := range []int{2, 3} {
		for _, stall := range []string{"control", "consumer"} {
			for _, action := range []string{"cancel", "close"} {
				t.Run(fmt.Sprintf("H%d/%s/%s", proto, stall, action), func(t *testing.T) {
					n := newLatencyNetwork(t, proto, "hot")
					n.warm(t)
					fixture := newLatencyExchange(t, true, true, "")
					fixture.media = bytes.Repeat([]byte("media-payload-"), 2048)
					fixture.mediaSize = 32 << 20
					slow := latencySample(fixture)
					slow.responseReady = make(chan *http.Response, 1)
					gate, peerGate := make(chan struct{}), make(chan struct{})
					release := sync.OnceFunc(func() { close(gate) })
					releasePeer := sync.OnceFunc(func() { close(peerGate) })
					ctx, cancel := context.WithCancel(t.Context())
					slowCtx, cancelSlow := context.WithCancel(ctx)
					defer cancelSlow()
					var workers sync.WaitGroup
					t.Cleanup(func() {
						cancel()
						release()
						releasePeer()
						done := make(chan struct{})
						go func() { workers.Wait(); close(done) }()
						awaitLatency(t, done, "concurrent workers shutdown")
					})
					if stall == "control" {
						slow.phase, slow.gate = "control", gate
					} else {
						slow.consumerGate = gate
					}
					slowRequest := n.request(t, slowCtx)
					slowDone := make(chan error, 1)
					workers.Go(func() {
						_, err := n.consume(slowRequest, slow, make([]byte, 32<<10), true)
						slowDone <- err
					})
					if stall == "control" {
						awaitLatency(t, slow.blocked, "control-tail gate")
					} else {
						awaitLatency(t, slow.mediaRead, "consumer pause after first payload")
					}
					short := newLatencyExchange(t, true, true, "")
					result, err := n.consume(n.request(t, ctx), short, make([]byte, 32<<10), true)
					if err != nil {
						t.Fatal("peer could not finish while the first stream was stalled", err)
					}
					n.validate(t, short, result)
					select {
					case <-gate:
						t.Fatal("stall gate opened before peer completion")
					default:
					}
					peer := newLatencyExchange(t, true, true, "media")
					peer.gate = peerGate
					peerRequest := n.request(t, ctx)
					type completion struct {
						result latencyResult
						err    error
					}
					peerDone := make(chan completion, 1)
					workers.Go(func() {
						result, err := n.consume(peerRequest, peer, make([]byte, 32<<10), true)
						peerDone <- completion{result, err}
					})
					awaitLatency(t, peer.mediaRead, "active peer before cancellation")
					if action == "cancel" {
						cancelSlow()
					} else {
						select {
						case response := <-slow.responseReady:
							response.Body.Close()
						case <-time.After(3 * time.Second):
							t.Fatal("missing slow response")
						}
					}
					release()
					select {
					case err := <-slowDone:
						if err == nil {
							t.Fatal("canceled stream completed successfully")
						}
					case <-time.After(3 * time.Second):
						t.Fatal("canceled stream did not stop")
					}
					awaitLatency(t, slow.upstreamDone, "canceled upstream shutdown")
					select {
					case completed := <-peerDone:
						t.Fatalf("active peer stopped before its tail was released: %v", completed.err)
					default:
					}
					releasePeer()
					select {
					case completed := <-peerDone:
						if completed.err != nil {
							t.Fatal(completed.err)
						}
						n.validate(t, peer, completed.result)
						if result.connection == "" || completed.result.connection != result.connection {
							t.Fatal("peer changed host connection identity")
						}
					case <-time.After(3 * time.Second):
						t.Fatal("active peer did not finish")
					}
					later := newLatencyExchange(t, true, true, "")
					result, err = n.consume(n.request(t, ctx), later, make([]byte, 32<<10), true)
					if err != nil {
						t.Fatal(err)
					}
					n.validate(t, later, result)
					n.assertIdle(t)
				})
			}
		}
	}
}

func TestLatencySustainedMedia(t *testing.T) {
	for _, proto := range []int{2, 3} {
		for _, mode := range []string{"direct", "host", "unmatched", "hot"} {
			t.Run(fmt.Sprintf("H%d/%s", proto, mode), func(t *testing.T) {
				n := newLatencyNetwork(t, proto, mode)
				n.warm(t)
				var peak int64
				for _, test := range []struct {
					size   int
					cancel bool
				}{{1 << 20, false}, {32 << 20, false}, {32 << 20, true}} {
					size := test.size
					x := newLatencyExchange(t, true, true, "media")
					x.raw = mode != "hot"
					x.media, x.mediaSize = bytes.Repeat([]byte("media-payload-"), 2048), size
					gate := make(chan struct{})
					release := sync.OnceFunc(func() { close(gate) })
					x.gate = gate
					ctx, cancel := context.WithCancel(t.Context())
					request := n.request(t, ctx)
					if x.raw {
						request.URL.Path = "/videoplayback"
					}
					type completion struct {
						result latencyResult
						err    error
					}
					done := make(chan completion, 1)
					finished := make(chan struct{})
					t.Cleanup(func() { cancel(); release(); awaitLatency(t, finished, "media consumer shutdown") })
					go func() {
						defer close(finished)
						result, err := n.consume(request, x, make([]byte, 32<<10), true)
						done <- completion{result, err}
					}()
					awaitLatency(t, x.mediaRead, "first media payload before tail release")
					if test.cancel {
						cancel()
					}
					release()
					completed := <-done
					cancel()
					if test.cancel {
						if completed.err == nil {
							t.Fatal("canceled media stream completed successfully")
						}
						awaitLatency(t, x.upstreamDone, "canceled media upstream shutdown")
						n.assertIdle(t)
						continue
					}
					if completed.err != nil {
						t.Fatal(completed.err)
					}
					n.validate(t, x, completed.result)
					n.assertIdle(t)
					if size == 1<<20 {
						peak = n.budget.Status().Peak
					} else if n.budget.Status().Peak != peak {
						t.Fatal("body budget grew with media size", peak, n.budget.Status())
					}
				}
			})
		}
	}
}

func BenchmarkLatencyControls(b *testing.B) {
	for _, proto := range []int{2, 3} {
		for _, size := range []int{64 << 10, 512 << 10, 2 << 20} {
			for _, ads := range []bool{false, true} {
				for _, mode := range []string{"direct", "host", "cold", "hot"} {
					b.Run(fmt.Sprintf("H%d/%dKiB/ads=%t/%s", proto, size>>10, ads, mode), func(b *testing.B) {
						actualMode := mode
						if mode == "hot" && !ads {
							actualMode = "hot-noads"
						}
						fixture, plainSize := latencyLargeControl(b, size, ads, false)
						benchmarkLatency(b, proto, actualMode, fixture)
						b.ReportMetric(float64(plainSize), "plain-B")
						b.ReportMetric(float64(len(fixture.control)), "wire-B")
					})
				}
			}
		}
	}
}

func BenchmarkLatencyCompressible(b *testing.B) {
	for _, proto := range []int{2, 3} {
		for _, mode := range []string{"host", "hot"} {
			b.Run(fmt.Sprintf("H%d/%s", proto, mode), func(b *testing.B) {
				fixture, plainSize := latencyLargeControl(b, 512<<10, true, true)
				benchmarkLatency(b, proto, mode, fixture)
				b.ReportMetric(float64(plainSize), "plain-B")
				b.ReportMetric(float64(len(fixture.control)), "wire-B")
			})
		}
	}
}

func BenchmarkLatencyMedia(b *testing.B) {
	for _, proto := range []int{2, 3} {
		for _, size := range []int{1 << 20, 32 << 20} {
			for _, mode := range []string{"direct", "host", "unmatched", "hot"} {
				b.Run(fmt.Sprintf("H%d/%dMiB/%s", proto, size>>20, mode), func(b *testing.B) {
					fixture := newLatencyExchange(b, true, true, "")
					fixture.media, fixture.mediaSize = bytes.Repeat([]byte("media-payload-"), 2048), size
					fixture.raw = mode != "hot"
					b.SetBytes(int64(size))
					benchmarkLatency(b, proto, mode, fixture)
				})
			}
		}
	}
}

func benchmarkLatency(b *testing.B, proto int, mode string, fixture *latencyExchange) {
	b.Helper()
	n := newLatencyNetwork(b, proto, mode)
	n.warm(b)
	scratch := make([]byte, 32<<10)
	request := func() *http.Request {
		r := n.request(b, b.Context())
		if fixture.raw {
			r.URL.Path = "/videoplayback"
		}
		return r
	}
	x := latencySample(fixture)
	result, err := n.consume(request(), x, scratch, true)
	if err != nil {
		b.Fatal(err)
	}
	n.validate(b, x, result)
	n.assertIdle(b)
	var control, media time.Duration
	b.ReportAllocs()
	for b.Loop() {
		x := latencySample(fixture)
		result, err := n.consume(request(), x, scratch, false)
		if err != nil {
			b.Fatal(err)
		}
		control += result.control
		media += result.media
	}
	n.assertIdle(b)
	b.ReportMetric(float64(control.Nanoseconds())/float64(b.N), "control-ns/op")
	b.ReportMetric(float64(media.Nanoseconds())/float64(b.N), "media-ns/op")
	b.ReportMetric(float64(n.budget.Status().Peak), "body-peak-B")
}
