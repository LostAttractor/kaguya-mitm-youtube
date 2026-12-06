// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"context"
	"errors"

	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/component/plugin/codec"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

type operation uint8

const (
	opPlayer operation = iota
	opWatch
	opAdBreak
	opInitPlayback
	opConfigRequest
	opLogRequest
	opConfig
	opLogEvent
	opUMP
	operationCount
	opUnmatched = operationCount
)

type operationMeta struct {
	key  string
	name string
	unit string
}

var operations = [operationCount]operationMeta{
	opPlayer:        {key: "player", name: "player", unit: "request"},
	opWatch:         {key: "get_watch", name: "get_watch", unit: "request"},
	opAdBreak:       {key: "ad_break", name: "ad_break", unit: "request"},
	opInitPlayback:  {key: "initplayback", name: "initplayback", unit: "request"},
	opConfigRequest: {key: "config", name: "config", unit: "request"},
	opLogRequest:    {key: "log_event", name: "log_event", unit: "request"},
	opConfig:        {key: "config_observation", name: "config", unit: "observation"},
	opLogEvent:      {key: "log_event_observation", name: "log_event", unit: "observation"},
	opUMP:           {key: "ump", name: "ump", unit: "control_candidate"},
}

type outcome uint8

const (
	notModified outcome = iota
	rewritten
	streaming
	observing
	keyMissing
	requestUnavailable
	clientUnidentified
	unsupportedResponse
	unsupportedEncoding
	unsupportedProfile
	rangeBypass
	statusBypass
	sizeLimit
	budgetExhausted
	invalidData
	unrecognized
	authenticationFailed
	readFailure
	upstreamFailure
	processingFailure
	canceled
	keyObserved
	outcomeCount
)

var outcomeNames = [outcomeCount]string{
	notModified: "not_modified", rewritten: "rewritten", streaming: "streaming", observing: "observing",
	keyMissing: "key_missing", requestUnavailable: "request_unavailable", clientUnidentified: "client_unidentified",
	unsupportedResponse: "unsupported_response", unsupportedEncoding: "unsupported_encoding", unsupportedProfile: "unsupported_profile",
	rangeBypass: "range_bypass", statusBypass: "status_bypass", sizeLimit: "size_limit", budgetExhausted: "budget_exhausted",
	invalidData: "invalid_data", unrecognized: "unrecognized", authenticationFailed: "authentication_failed",
	readFailure: "read_error", upstreamFailure: "upstream_error", processingFailure: "processing_error", canceled: "canceled", keyObserved: "key_observed",
}

type diagnostics struct {
	outcomes *plugin.OutcomeRecorder
}

func (d *diagnostics) record(op operation, result outcome) {
	if d == nil || d.outcomes == nil || op >= operationCount || result >= outcomeCount {
		return
	}
	d.outcomes.Record(operations[op].key, outcomeNames[result])
}

func operationDisplay(key string) (name, unit string, order int) {
	for i, spec := range operations {
		if spec.key == key {
			return spec.name, spec.unit, i
		}
	}
	return key, "operation", int(operationCount)
}

func errorOutcome(err error, fallback outcome) outcome {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return canceled
	case errors.Is(err, membuffer.ErrBudgetExhausted):
		return budgetExhausted
	case errors.Is(err, membuffer.ErrTooLarge), errors.Is(err, errMessageSize):
		return sizeLimit
	case errors.Is(err, errUnsupportedEncoding), errors.Is(err, codec.ErrUnsupported):
		return unsupportedEncoding
	case errors.Is(err, errAuthentication):
		return authenticationFailed
	case errors.Is(err, errUnknown):
		return unrecognized
	case errors.Is(err, errWire), errors.Is(err, errWireField), errors.Is(err, errJSONShape):
		return invalidData
	default:
		return fallback
	}
}
