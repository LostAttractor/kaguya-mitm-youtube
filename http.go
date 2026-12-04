// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"context"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

func classifyRequest(r *http.Request) operation {
	if r == nil || r.URL == nil || r.URL.User != nil || r.URL.Scheme != "https" || r.URL.Port() != "" && r.URL.Port() != "443" {
		return opUnmatched
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		return opUnmatched
	}
	host := strings.ToLower(strings.TrimSuffix(r.URL.Hostname(), "."))
	path := r.URL.EscapedPath()
	if strings.HasSuffix(host, ".googlevideo.com") && len(host) > len(".googlevideo.com") {
		if path == "/initplayback" && r.Method == http.MethodPost {
			return opInitPlayback
		}
		return opUnmatched
	}
	if host != "youtubei.googleapis.com" && host != "youtubei-att.googleapis.com" {
		return opUnmatched
	}
	switch path {
	case "/youtubei/v1/player/ad_break":
		if r.Method == http.MethodPost {
			return opAdBreak
		}
		return opUnmatched
	case "/youtubei/v1/player":
		return opPlayer
	case "/youtubei/v1/get_watch":
		return opWatch
	case "/youtubei/v1/config":
		return opConfigRequest
	case "/youtubei/v1/log_event":
		return opLogRequest
	default:
		return opUnmatched
	}
}

func (p *youtube) Wrap(flow plugin.Flow, next plugin.Handler) plugin.Handler {
	return func(e *plugin.Exchange) (*plugin.Response, error) {
		r := e.Request.Head
		op := classifyRequest(r)
		if op == opUnmatched {
			return next(e)
		}
		result := notModified
		defer func() { p.stats.record(op, result) }()
		if r.Header.Get("Range") != "" {
			result = rangeBypass
			response, err := next(e)
			if err != nil {
				result = errorOutcome(err, upstreamFailure)
			}
			return response, err
		}
		client, identified := identify(flow, r)
		if op == opLogRequest && identified && p.keys.shouldRefresh(client, time.Now()) {
			r.Header.Del("X-Youtube-Hot-Hash-Data")
		}
		var key keyMaterial
		var hasKey bool
		var stop func()
		keyResult := requestUnavailable
		if op == opInitPlayback {
			switch {
			case !identified:
				keyResult = clientUnidentified
			case !identityEncoding(r.Header.Values("Content-Encoding")...):
				keyResult = unsupportedEncoding
			default:
				if obsStop, err := e.Request.Body().Observe(maxRequest, func(data []byte) {
					if encrypted, err := requestKey(data); err == nil {
						key, hasKey = p.keys.selectKey(client, encrypted, time.Now())
						if !hasKey {
							keyResult = keyMissing
						}
					}
				}); err == nil {
					stop = obsStop
					defer stop()
				}
			}
		}
		response, err := next(e)
		if stop != nil {
			stop()
		}
		if err != nil {
			result = errorOutcome(err, upstreamFailure)
			if response != nil {
				_ = response.Close()
			}
			return nil, err
		}
		head := response.Head
		if head.StatusCode != http.StatusOK {
			result = statusBypass
			return response, nil
		}
		if head.Header.Get("Content-Range") != "" {
			result = rangeBypass
			return response, nil
		}
		if op == opInitPlayback {
			media, _, err := mime.ParseMediaType(head.Header.Get("Content-Type"))
			if err != nil || media != "application/vnd.yt-ump" {
				result = unsupportedResponse
				return response, nil
			}
			if !identityEncoding(head.Header.Values("Content-Encoding")...) {
				result = unsupportedEncoding
				return response, nil
			}
			result = keyResult
			if hasKey {
				ctx := r.Context()
				if err := response.Body().Transform(func(source io.ReadCloser) (io.ReadCloser, error) {
					body := newUMPBody(ctx, source, p.budget, key)
					body.observation = &p.observation
					body.stats = &p.stats
					return body, nil
				}); err != nil {
					result = errorOutcome(err, processingFailure)
					_ = response.Close()
					return nil, err
				}
				result = streaming
			}
			if err := response.SetDelivery(plugin.DeliveryStreaming); err != nil {
				result = errorOutcome(err, processingFailure)
				_ = response.Close()
				return nil, err
			}
			return response, nil
		}
		jsonBody, valid := bodyType(head.Header.Get("Content-Type"))
		if !valid || op == opAdBreak && !jsonBody || op == opWatch && jsonBody {
			result = unsupportedResponse
			return response, nil
		}
		encoding, supported := contentEncoding(head.Header.Values("Content-Encoding")...)
		if !supported {
			result = unsupportedEncoding
			return response, nil
		}
		if head.ContentLength > maxBody {
			result = sizeLimit
			return response, nil
		}
		if op == opConfigRequest || op == opLogRequest {
			if jsonBody {
				result = unsupportedResponse
				return response, nil
			}
			if !identified {
				result = clientUnidentified
				return response, nil
			}
			observation := opConfig
			if op == opLogRequest {
				observation = opLogEvent
			}
			p.observeConfiguration(r.Context(), response, client, encoding, observation)
			result = observing
			return response, nil
		}
		result = p.rewriteResponse(r.Context(), response, op, jsonBody, encoding)
		return response, nil
	}
}

func (p *youtube) observeConfiguration(ctx context.Context, response *plugin.Response, client clientID, encoding string, op operation) {
	_, _ = response.Body().Observe(maxBody, func(data []byte) {
		result := unrecognized
		defer func() { p.stats.record(op, result) }()
		w := &workspace{ctx: ctx, budget: p.budget, used: int64(cap(data))}
		defer w.close()
		data, err := decodeContent(data, encoding, w)
		if err != nil {
			result = errorOutcome(err, invalidData)
			return
		}
		observed, err := parseConfigKey(data)
		if err != nil {
			result = errorOutcome(err, invalidData)
			return
		}
		p.keys.observe(client, observed, time.Now())
		result = keyObserved
	})
}

func (p *youtube) rewriteResponse(ctx context.Context, response *plugin.Response, op operation, jsonBody bool, encoding string) outcome {
	snapshot, err := response.Body().Snapshot(ctx, maxBody)
	if err != nil {
		snapshot.Close()
		return errorOutcome(err, readFailure)
	}
	defer snapshot.Close()
	defer p.observation.stage("memory_transform", time.Now())
	w := &workspace{ctx: ctx, budget: p.budget, used: int64(cap(snapshot.Bytes()))}
	defer w.close()
	data, err := decodeContent(snapshot.Bytes(), encoding, w)
	if err != nil {
		return errorOutcome(err, invalidData)
	}
	var changed bool
	if op == opAdBreak {
		data, changed, err = rewriteAdBreakJSON(data, w)
	} else {
		kind := kindPlayer
		if op == opWatch {
			kind = kindWatch
		}
		data, changed, err = rewriteMessage(data, kind, jsonBody, w)
	}
	if err != nil {
		return errorOutcome(err, invalidData)
	}
	if !changed {
		return notModified
	}
	if int64(len(data)) > maxWork-w.used {
		return sizeLimit
	}
	view, err := membuffer.Copy(data, p.budget)
	if err != nil {
		return errorOutcome(err, processingFailure)
	}
	defer view.Close()
	if err := response.Body().Replace(view); err != nil {
		return errorOutcome(err, processingFailure)
	}
	return rewritten
}

func identityEncoding(values ...string) bool {
	encoding, supported := contentEncoding(values...)
	return supported && encoding == "identity"
}
