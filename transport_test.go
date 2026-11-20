// SPDX-License-Identifier: AGPL-3.0-only

package youtube

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/daeuniverse/dae/component/plugin"
	"github.com/daeuniverse/dae/pkg/membuffer"
	"github.com/daeuniverse/quic-go/http3"
)

func TestEncryptedPlaybackOverHTTP2AndHTTP3(t *testing.T) {
	for _, proto := range []string{"h2", "h3"} {
		t.Run(proto, func(t *testing.T) {
			budget := membuffer.NewBudget(128 << 20)
			p := &youtube{budget: budget, keys: newKeyState()}
			id := []byte("transport key")
			r, _ := http.NewRequest("POST", "https://rr1.googlevideo.com/initplayback", nil)
			clientID, _ := identify(testFlow, r)
			p.keys.observe(clientID, observedKey{sha256.Sum256(id), testKey, time.Hour}, time.Now())
			h, d, want := testOnesie(t, 25, 1, true)
			upstream := ytJoin(frame(10, h), frame(11, d), frame(21, []byte("media")))
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				business := r.Clone(r.Context())
				business.URL.Scheme = "https"
				business.URL.Host = "rr1.googlevideo.com"
				req, forward := plugin.NewHostRequest(business, plugin.RequestOptions{Budget: budget})
				result, err := p.Wrap(testFlow, func(e *plugin.Exchange) (*plugin.Response, error) {
					wire := forwardRequest(t, forward)
					_, err := io.Copy(io.Discard, wire.Body)
					wire.Body.Close()
					if err != nil {
						return nil, err
					}
					return e.NewResponse(testResponse(upstream, "application/vnd.yt-ump")), nil
				})(&plugin.Exchange{Request: req})
				if err != nil {
					t.Error(err)
					http.Error(w, "fixture failed", 500)
					return
				}
				response := takeResponse(t, result)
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
			tlsServer := httptest.NewUnstartedServer(handler)
			tlsServer.EnableHTTP2 = true
			tlsServer.StartTLS()
			defer tlsServer.Close()
			url := tlsServer.URL + "/initplayback"
			client := tlsServer.Client()
			client.Timeout = 5 * time.Second
			if proto == "h3" {
				conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				server := &http3.Server{TLSConfig: tlsServer.TLS.Clone(), Handler: handler}
				done := make(chan error, 1)
				go func() { done <- server.Serve(conn) }()
				defer func() {
					server.Close()
					conn.Close()
					select {
					case <-done:
					case <-time.After(3 * time.Second):
						t.Error("H3 server did not stop")
					}
				}()
				roots := x509.NewCertPool()
				roots.AddCert(tlsServer.Certificate())
				transport := &http3.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}
				defer transport.Close()
				client = &http.Client{Transport: transport, Timeout: 5 * time.Second}
				url = "https://" + conn.LocalAddr().String() + "/initplayback"
			}
			request, err := http.NewRequestWithContext(t.Context(), "POST", url, bytes.NewReader(ytBytes(3, ytBytes(5, id))))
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
			if proto == "h2" && response.ProtoMajor != 2 || proto == "h3" && response.ProtoMajor != 3 {
				t.Fatal(response.Proto)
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
