// SPDX-License-Identifier: AGPL-3.0-only

package youtube

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/daeuniverse/dae/pkg/membuffer"
	"github.com/prometheus/client_golang/prometheus"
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
)

var operations = [operationCount]struct{ name, unit string }{
	opPlayer:        {"player", "request"},
	opWatch:         {"get_watch", "request"},
	opAdBreak:       {"ad_break", "request"},
	opInitPlayback:  {"initplayback", "request"},
	opConfigRequest: {"config", "request"},
	opLogRequest:    {"log_event", "request"},
	opConfig:        {"config", "observation"},
	opLogEvent:      {"log_event", "observation"},
	opUMP:           {"ump", "control_candidate"},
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

var processingDesc = prometheus.NewDesc("youtube_processing_total", "YouTube processing decisions by operation, counting unit, and outcome; rewrites do not prove client delivery.", []string{"operation", "unit", "outcome"}, nil)

type diagnostics struct {
	counts [operationCount][outcomeCount]atomic.Uint64
}

type outcomeReport struct {
	Outcome string `json:"outcome"`
	Count   uint64 `json:"count"`
}

type operationReport struct {
	Operation string          `json:"operation"`
	Unit      string          `json:"unit"`
	Outcomes  []outcomeReport `json:"outcomes"`
}

type diagnosticReport struct {
	Operations []operationReport `json:"operations"`
}

func (d *diagnostics) record(op operation, result outcome) {
	if d != nil {
		d.counts[op][result].Add(1)
	}
}

func (d *diagnostics) snapshot() diagnosticReport {
	report := diagnosticReport{Operations: []operationReport{}}
	for op, spec := range operations {
		entry := operationReport{Operation: spec.name, Unit: spec.unit}
		for result, name := range outcomeNames {
			if count := d.counts[op][result].Load(); count != 0 {
				entry.Outcomes = append(entry.Outcomes, outcomeReport{Outcome: name, Count: count})
			}
		}
		if len(entry.Outcomes) != 0 {
			report.Operations = append(report.Operations, entry)
		}
	}
	return report
}

func (p *youtube) Report() any { return p.stats.snapshot() }

func (p *youtube) Describe(ch chan<- *prometheus.Desc) {
	ch <- processingDesc
	if p.observation.stages != nil {
		p.observation.stages.Describe(ch)
	}
}

func (p *youtube) Collect(ch chan<- prometheus.Metric) {
	for _, op := range p.stats.snapshot().Operations {
		for _, result := range op.Outcomes {
			ch <- prometheus.MustNewConstMetric(processingDesc, prometheus.CounterValue, float64(result.Count), op.Operation, op.Unit, result.Outcome)
		}
	}
	if p.observation.stages != nil {
		p.observation.stages.Collect(ch)
	}
}

func errorOutcome(err error, fallback outcome) outcome {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return canceled
	case errors.Is(err, membuffer.ErrBudgetExhausted):
		return budgetExhausted
	case errors.Is(err, membuffer.ErrTooLarge), errors.Is(err, errMessageSize):
		return sizeLimit
	case errors.Is(err, errUnsupportedEncoding):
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

func requestOperation(path endpoint) operation {
	switch path {
	case playerEndpoint:
		return opPlayer
	case watchEndpoint:
		return opWatch
	case adBreakEndpoint:
		return opAdBreak
	case initEndpoint:
		return opInitPlayback
	case configEndpoint:
		return opConfigRequest
	case logEndpoint:
		return opLogRequest
	default:
		return operationCount
	}
}
