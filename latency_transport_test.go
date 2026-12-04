// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	localca "github.com/LostAttractor/kaguya/component/ca"
	"github.com/LostAttractor/kaguya/component/mitm"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/component/pluginhost"
	"github.com/LostAttractor/kaguya/pkg/config_parser"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"github.com/LostAttractor/quic-go"
	"github.com/LostAttractor/quic-go/http3"
)

type latencyExchange struct {
	consumerGate                                      <-chan struct{}
	responseReady                                     chan *http.Response
	start                                             time.Time
	mu                                                sync.Mutex
	times                                             map[string]time.Duration
	phase                                             string
	delay                                             time.Duration
	gate                                              <-chan struct{}
	blocked, upstreamEntered, upstreamDone, mediaRead chan struct{}
	knownLength                                       bool
	header, data, clean, control, media               []byte
	mediaSize                                         int
	raw                                               bool
	connection                                        string
}

func newLatencyExchange(t testing.TB, ads, known bool, phase string) *latencyExchange {
	h, d, clean := testOnesie(t, 25, 1, ads)
	return &latencyExchange{
		times: make(map[string]time.Duration), phase: phase, delay: 40 * time.Millisecond,
		blocked: make(chan struct{}), upstreamEntered: make(chan struct{}), upstreamDone: make(chan struct{}), mediaRead: make(chan struct{}),
		knownLength: known, header: h, data: d, clean: clean, control: ytJoin(frame(10, h), frame(11, d)),
		media: []byte("first-media-and-tail"), mediaSize: len("first-media-and-tail"),
	}
}

func (x *latencyExchange) mark(stage string) {
	if x.times == nil {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.times[stage] = time.Since(x.start)
}

func (x *latencyExchange) wait(ctx context.Context, stage string) bool {
	if stage != x.phase {
		return true
	}
	x.mark("blocked")
	close(x.blocked)
	if x.gate != nil {
		select {
		case <-x.gate:
		case <-ctx.Done():
			return false
		}
	} else {
		timer := time.NewTimer(x.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return false
		}
	}
	x.mark("released")
	return true
}

type latencyPlugin struct {
	plugin.HTTPPlugin
	enabled bool
	network *latencyNetwork
}

func (p *latencyPlugin) Close() error { return p.HTTPPlugin.(io.Closer).Close() }
func (p *latencyPlugin) Wrap(flow plugin.Flow, next plugin.Handler) plugin.Handler {
	observedNext := func(e *plugin.Exchange) (*plugin.Response, error) {
		x := p.network.exchange(e.Request.Head)
		if x != nil {
			x.mark("next")
		}
		r, err := next(e)
		if x != nil {
			x.mark("upstreamHeaders")
		}
		return r, err
	}
	wrapped := plugin.Handler(observedNext)
	if p.enabled {
		wrapped = p.HTTPPlugin.Wrap(flow, wrapped)
	}
	return func(e *plugin.Exchange) (*plugin.Response, error) {
		x := p.network.exchange(e.Request.Head)
		if x != nil {
			x.mu.Lock()
			x.connection, _ = plugin.IDs(e.Request.Head.Context())
			x.mu.Unlock()
		}
		r, err := wrapped(e)
		if x != nil {
			x.mark("wrapReturn")
		}
		return r, err
	}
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

func awaitLatencyBudget(t testing.TB, budget *membuffer.Budget) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for budget.Status().Used != 0 {
		select {
		case <-ticker.C:
		case <-timeout.C:
			t.Fatal("timed out waiting for the host to release body budget", budget.Status())
		}
	}
}

func latencyAuthority(t testing.TB) (*localca.Authority, *x509.CertPool) {
	t.Helper()
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca.key")
	if err := localca.Generate(cert, key, "YouTube latency fixture", time.Hour); err != nil {
		t.Fatal(err)
	}
	a, err := localca.Load(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	root, err := localca.ReadCertificate(cert)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	return a, roots
}

func latencyPacketConn(t testing.TB) net.PacketConn {
	t.Helper()
	p, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

func latencyClient(t testing.TB, proto int, name string, a *localca.Authority, roots *x509.CertPool, host *mitm.Host, handler http.Handler, connections *latencyConnections) *http.Client {
	t.Helper()
	flow := plugin.Flow{Host: name, Port: 443, Source: netip.MustParseAddrPort("127.0.0.1:12345")}
	verified := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	if proto == 2 {
		up := httptest.NewUnstartedServer(handler)
		up.EnableHTTP2 = true
		up.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
			connections.upstream.Add(1)
			return ctx
		}
		up.TLS = a.TLSConfig(name)
		up.TLS.NextProtos = []string{"h2"}
		up.StartTLS()
		t.Cleanup(up.Close)
		target := up.Listener.Addr().String()
		if host != nil {
			plan := func(*http.Request) (mitm.UpstreamPlan, error) {
				return mitm.UpstreamPlan{Key: name, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
					if address != net.JoinHostPort(name, "443") {
						return nil, fmt.Errorf("non-fixture address: %s", address)
					}
					return (&net.Dialer{}).DialContext(ctx, "tcp4", up.Listener.Addr().String())
				}}, nil
			}
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			var active sync.Map
			var workers sync.WaitGroup
			accepted := make(chan struct{})
			go func() {
				defer close(accepted)
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					active.Store(conn, struct{}{})
					workers.Go(func() {
						defer active.Delete(conn)
						defer conn.Close()
						if err := host.ServeConn(conn, flow, plan); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, io.EOF) {
							t.Errorf("H2 host: %v", err)
						}
					})
				}
			}()
			t.Cleanup(func() {
				listener.Close()
				awaitLatency(t, accepted, "H2 accept shutdown")
				active.Range(func(key, _ any) bool { key.(net.Conn).Close(); return true })
				done := make(chan struct{})
				go func() { workers.Wait(); close(done) }()
				awaitLatency(t, done, "H2 host shutdown")
			})
			target = listener.Addr().String()
		}
		transport := &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: verified, DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			if address != net.JoinHostPort(name, "443") {
				return nil, fmt.Errorf("non-fixture address: %s", address)
			}
			conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", target)
			if err == nil {
				connections.downstream.Add(1)
			}
			return conn, err
		}}
		t.Cleanup(transport.CloseIdleConnections)
		return &http.Client{Transport: transport, Timeout: 5 * time.Second}
	}
	upPackets := latencyPacketConn(t)
	up := &http3.Server{TLSConfig: a.TLSConfig(name), Handler: handler, ConnContext: func(ctx context.Context, _ *quic.Conn) context.Context {
		connections.upstream.Add(1)
		return ctx
	}}
	upDone := make(chan struct{})
	go func() { defer close(upDone); _ = up.Serve(upPackets) }()
	t.Cleanup(func() { up.Close(); awaitLatency(t, upDone, "H3 upstream shutdown") })
	clientPackets := latencyPacketConn(t)
	clientQUIC := &quic.Transport{Conn: clientPackets}
	t.Cleanup(func() { clientQUIC.Close() })
	target := upPackets.LocalAddr()
	if host != nil {
		intercepted := latencyPacketConn(t)
		flow.Source = netip.MustParseAddrPort(clientPackets.LocalAddr().String())
		flow.Destination = netip.MustParseAddrPort(intercepted.LocalAddr().String())
		tcpPlan := func(*http.Request) (mitm.UpstreamPlan, error) {
			t.Error("H3 fell back to TCP")
			return mitm.UpstreamPlan{}, errors.New("unexpected TCP fallback")
		}
		packetPlan := func(*http.Request) (mitm.UpstreamPlan, error) {
			return mitm.UpstreamPlan{Key: name, DialPacket: func(_ context.Context, address string) (net.PacketConn, net.Addr, error) {
				if address != net.JoinHostPort(name, "443") {
					return nil, nil, fmt.Errorf("non-fixture address: %s", address)
				}
				conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
				return conn, upPackets.LocalAddr(), err
			}}, nil
		}
		served := make(chan struct{})
		go func() {
			defer close(served)
			if err := host.ServePacketConn(intercepted, flow, tcpPlan, packetPlan); err != nil {
				t.Errorf("H3 host: %v", err)
			}
		}()
		t.Cleanup(func() { intercepted.Close(); awaitLatency(t, served, "H3 host shutdown") })
		target = intercepted.LocalAddr()
	}
	transport := &http3.Transport{TLSClientConfig: verified, Dial: func(ctx context.Context, address string, cfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		if address != net.JoinHostPort(name, "443") {
			return nil, fmt.Errorf("non-fixture address: %s", address)
		}
		conn, err := clientQUIC.Dial(ctx, target, cfg, qc)
		if err == nil {
			connections.downstream.Add(1)
		}
		return conn, err
	}}
	t.Cleanup(func() { transport.Close() })
	return &http.Client{Transport: transport, Timeout: 5 * time.Second}
}

type latencyNetwork struct {
	client      *http.Client
	mu          sync.Mutex
	exchanges   map[string]*latencyExchange
	serial      uint64
	connections latencyConnections
	budget      *membuffer.Budget
	host        *mitm.Host
	mode        string
	proto       int
}

type latencyConnections struct {
	downstream atomic.Int64
	upstream   atomic.Int64
}

func (n *latencyNetwork) exchange(r *http.Request) *latencyExchange {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.exchanges[r.Header.Get("X-Latency-Exchange")]
}

func (n *latencyNetwork) track(r *http.Request, x *latencyExchange) func() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.exchanges == nil {
		n.exchanges = make(map[string]*latencyExchange)
	}
	n.serial++
	id := strconv.FormatUint(n.serial, 10)
	r.Header.Set("X-Latency-Exchange", id)
	x.start = time.Now()
	n.exchanges[id] = x
	return func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		delete(n.exchanges, id)
	}
}

func newLatencyNetwork(t testing.TB, proto int, mode string) *latencyNetwork {
	t.Helper()
	n := &latencyNetwork{mode: mode, proto: proto, budget: membuffer.NewBudget(128 << 20)}
	a, roots := latencyAuthority(t)
	if mode != "direct" {
		definition := plugin.Definition{Configure: func(spec plugin.Spec) (plugin.Configured, error) {
			cfg, err := Configure(spec)
			if err != nil {
				return plugin.Configured{}, err
			}
			build := cfg.Build
			cfg.Build = func(ctx context.Context, services plugin.RuntimeServices) (plugin.Plugin, error) {
				p, err := build(ctx, services)
				if err != nil {
					return nil, err
				}
				return &latencyPlugin{p.(plugin.HTTPPlugin), mode != "host", n}, nil
			}
			return cfg, nil
		}}
		configured, err := pluginhost.Configure(map[string]plugin.Definition{"youtube": definition}, []plugin.Spec{{ID: "youtube", Type: "youtube", Config: &config_parser.Section{Name: "youtube"}}})
		if err != nil {
			t.Fatal(err)
		}
		n.host, err = mitm.Load(t.Context(), configured, mitm.Options{Authority: a, BodyMemory: n.budget, UpstreamTLSConfig: &tls.Config{RootCAs: roots}}, plugin.ResourceServices{}, plugin.RuntimeServices{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := n.host.Close(); err != nil {
				t.Error(err)
			}
			if n.budget.Status().Used != 0 {
				t.Error("body budget is still held after host shutdown", n.budget.Status())
			}
		})
	}
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != proto {
			t.Errorf("upstream protocol=%s, want H%d", r.Proto, proto)
		}
		x := n.exchange(r)
		if x != nil {
			x.mark("upstream")
			close(x.upstreamEntered)
			defer close(x.upstreamDone)
		}
		requestBody, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		if r.URL.Path == "/youtubei/v1/config" {
			w.Header().Set("Content-Type", "application/x-protobuf")
			_, _ = w.Write(configFixture(testKey, []byte("latency-key"), 3600))
			return
		}
		if x == nil {
			_, _ = w.Write([]byte("warm"))
			return
		}
		if !bytes.Equal(requestBody, ytBytes(3, ytBytes(5, []byte("latency-key")))) {
			t.Error("upstream request body changed")
		}
		control := x.control
		var framing [10]byte
		mediaHeader := appendUMPInt(framing[:0], 21)
		mediaHeader = appendUMPInt(mediaHeader, uint32(x.mediaSize))
		w.Header().Set("Content-Type", "application/vnd.yt-ump")
		if x.raw {
			control, mediaHeader = nil, nil
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		w.Header().Set("ETag", "original")
		if x.knownLength {
			w.Header().Set("Content-Length", strconv.Itoa(len(control)+len(mediaHeader)+x.mediaSize))
		}
		if !x.wait(r.Context(), "headers") {
			return
		}
		w.WriteHeader(http.StatusOK)
		controller := http.NewResponseController(w)
		if controller.Flush() != nil {
			return
		}
		write := func(b []byte) bool { _, err := w.Write(b); return err == nil && controller.Flush() == nil }
		if len(control) != 0 {
			if !write(control[:len(control)-1]) || !x.wait(r.Context(), "control") {
				return
			}
			if _, err := w.Write(control[len(control)-1:]); err != nil {
				return
			}
		}
		if _, err := w.Write(mediaHeader); err != nil {
			return
		}
		first := 1
		if x.raw {
			first = min(len(x.media), x.mediaSize)
		}
		if !write(x.media[:first]) || !x.wait(r.Context(), "media") {
			return
		}
		for sent := first; sent < x.mediaSize; {
			offset := sent % len(x.media)
			chunk := x.media[offset : offset+min(len(x.media)-offset, x.mediaSize-sent)]
			count, err := w.Write(chunk)
			if err != nil {
				return
			}
			sent += count
		}
	})
	n.client = latencyClient(t, proto, "rr1.googlevideo.com", a, roots, n.host, upstream, &n.connections)
	if mode == "hot" || mode == "hot-noads" || mode == "unmatched" {
		configClient := latencyClient(t, proto, "youtubei.googleapis.com", a, roots, n.host, upstream, new(latencyConnections))
		r, err := configClient.Post("https://youtubei.googleapis.com/youtubei/v1/config", "application/x-protobuf", nil)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, r.Body)
		r.Body.Close()
		if err != nil || r.StatusCode != 200 || r.ProtoMajor != proto {
			t.Fatal("configuration observation failed", err, r.Status)
		}
	}
	return n
}

func (n *latencyNetwork) request(t testing.TB, ctx context.Context) *http.Request {
	t.Helper()
	path := "/initplayback"
	if n.mode == "unmatched" {
		path = "/videoplayback"
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://rr1.googlevideo.com"+path, bytes.NewReader(ytBytes(3, ytBytes(5, []byte("latency-key")))))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (n *latencyNetwork) measure(t testing.TB, x *latencyExchange) map[string]time.Duration {
	t.Helper()
	return n.measureRequest(t, x, n.request(t, t.Context()))
}

func (n *latencyNetwork) measureRequest(t testing.TB, x *latencyExchange, r *http.Request) map[string]time.Duration {
	t.Helper()
	untrack := n.track(r, x)
	defer untrack()
	response, err := n.client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	x.mark("clientHeaders")
	if response.ProtoMajor != n.proto || response.StatusCode != http.StatusOK {
		t.Fatal(response.Status, response.Proto)
	}
	if n.mode == "cold" {
		length := int64(-1)
		if x.knownLength {
			length = int64(len(frame(10, x.header)) + len(frame(11, x.data)) + len(frame(21, x.media)))
		}
		if response.ContentLength != length || response.Header.Get("ETag") != "original" {
			t.Fatal("cold bypass changed length or validator fields", response.ContentLength, response.Header)
		}
	}
	var first [1]byte
	if _, err := io.ReadFull(response.Body, first[:]); err != nil {
		t.Fatal(err)
	}
	x.mark("controlPrefix")
	reader := io.MultiReader(bytes.NewReader(first[:]), response.Body)
	var parts [2][]byte
	for i := range parts {
		var raw [10]byte
		_, typ, size, err := readUMPHeader(reader, &raw)
		if err != nil || typ != uint32(10+i) {
			t.Fatal("control frame header", typ, err)
		}
		parts[i] = make([]byte, size)
		if _, err := io.ReadFull(reader, parts[i]); err != nil {
			t.Fatal(err)
		}
	}
	x.mark("controlComplete")
	var raw [10]byte
	_, typ, size, err := readUMPHeader(reader, &raw)
	if err != nil || typ != 21 || int(size) != len(x.media) {
		t.Fatal("media frame header", typ, size, err)
	}
	if _, err := io.ReadFull(reader, first[:]); err != nil || first[0] != x.media[0] {
		t.Fatal("first media payload", err)
	}
	x.mark("media")
	close(x.mediaRead)
	tail, err := io.ReadAll(reader)
	x.mark("end")
	if err != nil || !bytes.Equal(tail, x.media[1:]) {
		t.Fatal("media tail", err)
	}
	awaitLatency(t, x.upstreamDone, "upstream stream completion")
	awaitLatencyBudget(t, n.budget)
	if n.mode == "hot" {
		if !bytes.Equal(decryptedPart(t, 25, 1, parts[0], parts[1]), x.clean) {
			t.Fatal("ads were not removed correctly from the control body")
		}
	} else if !bytes.Equal(parts[0], x.header) || !bytes.Equal(parts[1], x.data) {
		t.Fatal("non-rewriting path changed control bytes")
	}
	if n.budget.Status().Used != 0 {
		t.Fatal("body budget was not released", n.budget.Status())
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.times
}

func TestLatencyHostStages(t *testing.T) {
	for _, proto := range []int{2, 3} {
		for _, mode := range []string{"direct", "host", "cold", "hot", "hot-noads", "unmatched"} {
			t.Run(fmt.Sprintf("H%d/%s", proto, mode), func(t *testing.T) {
				n := newLatencyNetwork(t, proto, mode)
				cold := n.measure(t, newLatencyExchange(t, mode != "hot-noads", false, ""))
				t.Logf("cold connection: complete control=%s, first media=%s", cold["controlComplete"], cold["media"])
				warm, err := n.client.Post("https://rr1.googlevideo.com/videoplayback", "application/octet-stream", nil)
				if err != nil {
					t.Fatal(err)
				}
				_, err = io.Copy(io.Discard, warm.Body)
				warm.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				for _, known := range []bool{false, true} {
					for _, phase := range []string{"", "headers", "control", "media"} {
						var samples []map[string]time.Duration
						for range 3 {
							samples = append(samples, n.measure(t, newLatencyExchange(t, mode != "hot-noads", known, phase)))
						}
						median := func(key string) string {
							values := make([]time.Duration, 0, len(samples))
							for _, s := range samples {
								if v, ok := s[key]; ok {
									values = append(values, v)
								}
							}
							if len(values) == 0 {
								return "-"
							}
							slices.Sort(values)
							return values[len(values)/2].Round(time.Microsecond).String()
						}
						t.Logf("known length=%v delayed stage=%q medians: next=%s upstream start=%s upstream headers=%s Wrap return=%s downstream headers=%s control prefix=%s complete control=%s first media=%s EOF=%s gate wait=%s release=%s", known, phase, median("next"), median("upstream"), median("upstreamHeaders"), median("wrapReturn"), median("clientHeaders"), median("controlPrefix"), median("controlComplete"), median("media"), median("end"), median("blocked"), median("released"))
					}
				}
			})
		}
	}
}

func TestLatencyHostMediaBeforeTail(t *testing.T) {
	for _, proto := range []int{2, 3} {
		for _, mode := range []string{"cold", "hot"} {
			for _, known := range []bool{false, true} {
				t.Run(fmt.Sprintf("H%d/%s/known-response-length=%v", proto, mode, known), func(t *testing.T) {
					n := newLatencyNetwork(t, proto, mode)
					x := newLatencyExchange(t, true, known, "media")
					gate := make(chan struct{})
					x.gate = gate
					var wg sync.WaitGroup
					release := sync.OnceFunc(func() { close(gate) })
					t.Cleanup(func() { release(); wg.Wait() })
					result := make(chan error, 1)
					wg.Go(func() {
						defer release()
						result <- waitLatency(x.mediaRead, "first payload delivery before the media tail")
					})
					n.measure(t, x)
					if err := <-result; err != nil {
						t.Fatal(err)
					}
				})
			}
		}
	}
}

func TestLatencyHostSlowUpload(t *testing.T) {
	for _, proto := range []int{2, 3} {
		for _, known := range []bool{false, true} {
			t.Run(fmt.Sprintf("H%d/known-request-length=%v", proto, known), func(t *testing.T) {
				n := newLatencyNetwork(t, proto, "hot")
				x := newLatencyExchange(t, true, false, "")
				input := ytBytes(3, ytBytes(5, []byte("latency-key")))
				source := newLatencyPipe(t, input[:len(input)-1], input[len(input)-1:])
				r := n.request(t, t.Context())
				r.Body, r.GetBody = source.body, nil
				if !known {
					r.ContentLength = -1
				}
				var wg sync.WaitGroup
				release := sync.OnceFunc(func() { close(source.gates[0]); close(source.gates[1]) })
				t.Cleanup(func() { release(); wg.Wait() })
				result := make(chan error, 1)
				wg.Go(func() {
					defer release()
					err := waitLatency(x.upstreamEntered, "real upstream entry before the upload tail")
					x.mark("uploadReleased")
					result <- err
				})
				n.measureRequest(t, x, r)
				if err := <-result; err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestLatencyHostCancellation(t *testing.T) {
	for _, proto := range []int{2, 3} {
		for _, phase := range []string{"control", "media"} {
			for _, action := range []string{"cancel", "close"} {
				t.Run(fmt.Sprintf("H%d/%s/%s", proto, phase, action), func(t *testing.T) {
					n := newLatencyNetwork(t, proto, "hot")
					x := newLatencyExchange(t, true, false, phase)
					x.gate = make(chan struct{})
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					r := n.request(t, ctx)
					untrack := n.track(r, x)
					defer untrack()
					response, err := n.client.Do(r)
					if err != nil {
						t.Fatal(err)
					}
					defer response.Body.Close()
					awaitLatency(t, x.blocked, "upstream gate")
					if action == "cancel" {
						cancel()
					} else {
						response.Body.Close()
					}
					awaitLatency(t, x.upstreamDone, "upstream shutdown after cancellation")
					awaitLatencyBudget(t, n.budget)
					if n.budget.Status().Used != 0 {
						t.Fatal("budget was not released after cancellation", n.budget.Status())
					}
				})
			}
		}
	}
}
