// SPDX-License-Identifier: AGPL-3.0-only

package youtube

import (
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/daeuniverse/dae/component/plugin"
	"github.com/daeuniverse/dae/pkg/membuffer"
)

type endpoint uint8

const (
	otherEndpoint endpoint = iota
	playerEndpoint
	watchEndpoint
	configEndpoint
	logEndpoint
	initEndpoint
	adBreakEndpoint
)

func classify(r *http.Request) endpoint {
	if r == nil || r.URL == nil || r.URL.User != nil || r.URL.Scheme != "https" || r.URL.Port() != "" && r.URL.Port() != "443" {
		return otherEndpoint
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		return otherEndpoint
	}
	host := strings.ToLower(strings.TrimSuffix(r.URL.Hostname(), "."))
	path := r.URL.EscapedPath()
	if strings.HasSuffix(host, ".googlevideo.com") && len(host) > len(".googlevideo.com") {
		if path == "/initplayback" && r.Method == http.MethodPost {
			return initEndpoint
		}
		return otherEndpoint
	}
	if host != "youtubei.googleapis.com" && host != "youtubei-att.googleapis.com" {
		return otherEndpoint
	}
	switch path {
	case "/youtubei/v1/player/ad_break":
		if r.Method == http.MethodPost {
			return adBreakEndpoint
		}
		return otherEndpoint
	case "/youtubei/v1/player":
		return playerEndpoint
	case "/youtubei/v1/get_watch":
		return watchEndpoint
	case "/youtubei/v1/config":
		return configEndpoint
	case "/youtubei/v1/log_event":
		return logEndpoint
	default:
		return otherEndpoint
	}
}

func (p *youtube) Wrap(flow plugin.Flow, next plugin.Handler) plugin.Handler {
	return func(e *plugin.Exchange) (*plugin.Response, error) {
		r := e.Request.Head
		path := classify(r)
		if path == otherEndpoint || r.Header.Get("Range") != "" {
			return next(e)
		}
		client, identified := identify(flow, r)
		if path == logEndpoint && identified && p.keys.shouldRefresh(client, time.Now()) {
			r.Header.Del("X-Youtube-Hot-Hash-Data")
		}
		var key keyMaterial
		var hasKey bool
		var stop func()
		if path == initEndpoint && identified && identityEncoding(r.Header.Get("Content-Encoding")) {
			stop = e.Request.Body().Observe(maxRequest, func(data []byte) {
				if encrypted, err := requestKey(data); err == nil {
					key, hasKey = p.keys.selectKey(client, encrypted, time.Now())
				}
			})
			defer stop()
		}
		response, err := next(e)
		if stop != nil {
			stop()
		}
		if err != nil {
			if response != nil {
				_ = response.Close()
			}
			return nil, err
		}
		head := response.Head
		if head.StatusCode != http.StatusOK || head.Header.Get("Content-Range") != "" {
			return response, nil
		}
		if path == initEndpoint {
			media, _, err := mime.ParseMediaType(head.Header.Get("Content-Type"))
			if err != nil || media != "application/vnd.yt-ump" || !identityEncoding(head.Header.Get("Content-Encoding")) {
				return response, nil
			}
			if hasKey {
				ctx := r.Context()
				if err := response.Body().Transform(func(source io.ReadCloser) (io.ReadCloser, error) {
					body := newUMPBody(ctx, source, p.budget, key)
					body.observation = &p.observation
					return body, nil
				}); err != nil {
					_ = response.Close()
					return nil, err
				}
			}
			response.SetDelivery(plugin.DeliveryStreaming)
			return response, nil
		}
		jsonBody, valid := bodyType(head.Header.Get("Content-Type"))
		if !valid || head.ContentLength > maxBody || path == adBreakEndpoint && !jsonBody {
			return response, nil
		}
		if path == configEndpoint || path == logEndpoint {
			if !jsonBody && identified {
				ctx, encoding := r.Context(), head.Header.Get("Content-Encoding")
				response.Body().Observe(maxBody, func(data []byte) {
					w := &workspace{ctx: ctx, budget: p.budget, used: int64(cap(data))}
					defer w.close()
					data, err := decodeContent(data, encoding, w)
					if err == nil {
						if observed, err := parseConfigKey(data); err == nil {
							p.keys.observe(client, observed, time.Now())
						}
					}
				})
			}
			return response, nil
		}
		snapshot, err := response.Body().Snapshot(maxBody)
		if err != nil {
			snapshot.Close()
			return response, nil
		}
		defer snapshot.Close()
		defer p.observation.stage("memory_transform", time.Now())
		w := &workspace{ctx: r.Context(), budget: p.budget, used: int64(cap(snapshot.Bytes()))}
		defer w.close()
		data, err := decodeContent(snapshot.Bytes(), head.Header.Get("Content-Encoding"), w)
		if err != nil {
			return response, nil
		}
		var changed bool
		if path == adBreakEndpoint {
			data, changed, err = rewriteAdBreakJSON(data, w)
		} else {
			kind := kindPlayer
			if path == watchEndpoint {
				kind = kindWatch
			}
			data, changed, err = rewriteMessage(data, kind, jsonBody, w)
		}
		if err != nil || !changed || int64(len(data)) > maxWork-w.used {
			return response, nil
		}
		view, err := membuffer.Copy(data, p.budget)
		if err != nil {
			return response, nil
		}
		defer view.Close()
		response.Body().Replace(view)
		return response, nil
	}
}

func identityEncoding(value string) bool {
	return value == "" || strings.EqualFold(strings.TrimSpace(value), "identity")
}
