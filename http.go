// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"cmp"
	"context"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/sirupsen/logrus"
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

func (p *youtube) handle(ctx context.Context, ex *plugin.HTTPExchange, next plugin.HTTPHandler) (*plugin.HTTPResponse, error) {
	r := ex.Request.Head
	op := classifyRequest(r)
	tr := ex.Trace()
	if op == opUnmatched {
		tr.SetOutcome("pass")
		tr.SetReason("unmatched")
		return next(ctx, ex)
	}
	tr.SetRule(operations[op].name)
	tr.SetAttr("operation", operations[op].name)
	result := notModified
	reason := ""
	defer func() {
		p.stats.record(op, result)
		tr.SetOutcome(outcomeNames[result])
		tr.SetReason(cmp.Or(reason, outcomeNames[result]))
	}()
	if r.Header.Get("Range") != "" {
		result = rangeBypass
		response, err := next(ctx, ex)
		if err != nil {
			result = errorOutcome(err, upstreamFailure)
		}
		return response, err
	}
	client, identified := identify(ex)
	if op == opLogRequest && identified && p.keys.shouldRefresh(client, time.Now()) {
		r.Header.Del("X-Youtube-Hot-Hash-Data")
		tr.Event("hot_hash_stripped")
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
			if obsStop, err := ex.Request.Body().Observe(maxRequest, func(data []byte) {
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
	response, err := next(ctx, ex)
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
			if err := response.Body().Transform(func(source io.ReadCloser) (io.ReadCloser, error) {
				body := newUMPBody(ctx, source, p.budget, key)
				body.observation = &p.observation
				body.logger = ex.Logger()
				body.stats = &p.stats
				body.trace = tr
				return body, nil
			}); err != nil {
				result = errorOutcome(err, processingFailure)
				_ = response.Close()
				return nil, err
			}
			result = streaming
			tr.Event("ump_transform_installed")
		}
		if err := response.SetDelivery(plugin.DeliveryStreaming); err != nil {
			result = errorOutcome(err, processingFailure)
			_ = response.Close()
			return nil, err
		}
		tr.SetAttr("delivery", "streaming")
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
	format := "protobuf"
	if jsonBody {
		format = "json"
	}
	tr.SetAttr("format", format)
	tr.SetAttr("encoding", encoding)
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
		tr.SetAttr("mode", "passive_observe")
		p.observeConfiguration(ctx, response, client, encoding, observation, tr)
		result = observing
		return response, nil
	}
	result, reason = p.rewriteResponse(ctx, ex.Logger(), response, op, jsonBody, encoding, tr)
	return response, nil
}

func (p *youtube) observeConfiguration(ctx context.Context, response *plugin.HTTPResponse, client clientID, encoding string, op operation, tr *plugin.TraceRecorder) {
	_, _ = response.Body().Observe(maxBody, func(data []byte) {
		result := unrecognized
		defer func() {
			p.stats.record(op, result)
			tr.Event("config_key_observation", plugin.TraceAttr{Key: "outcome", Value: outcomeNames[result]})
		}()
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

func (p *youtube) rewriteResponse(ctx context.Context, logger *logrus.Entry, response *plugin.HTTPResponse, op operation, jsonBody bool, encoding string, tr *plugin.TraceRecorder) (outcome, string) {
	snapshot, err := response.Body().Snapshot(ctx, maxBody)
	if err != nil {
		snapshot.Close()
		return errorOutcome(err, readFailure), ""
	}
	defer snapshot.Close()
	defer p.observation.stageWith(logger, "memory_transform", time.Now())
	w := &workspace{ctx: ctx, budget: p.budget, used: int64(cap(snapshot.Bytes()))}
	defer w.close()
	data, err := decodeContent(snapshot.Bytes(), encoding, w)
	if err != nil {
		return errorOutcome(err, invalidData), ""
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
		return errorOutcome(err, invalidData), ""
	}
	if !changed {
		return notModified, ""
	}
	if int64(len(data)) > maxWork-w.used {
		return sizeLimit, ""
	}
	if err := response.Body().ReplaceBytes(data); err != nil {
		return errorOutcome(err, processingFailure), ""
	}
	if op == opAdBreak {
		tr.Event("ad_break_rewritten")
		return rewritten, "ad_throttled_enabled"
	}
	tr.Event("player_rewritten")
	return rewritten, "player_rewritten"
}

func identityEncoding(values ...string) bool {
	encoding, supported := contentEncoding(values...)
	return supported && encoding == "identity"
}
