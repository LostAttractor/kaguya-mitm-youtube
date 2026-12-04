// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"sync"
	"testing"

	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/config_parser"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"github.com/prometheus/client_golang/prometheus"
)

func TestContentEncodingAdmission(t *testing.T) {
	for _, test := range []struct {
		values []string
		name   string
		valid  bool
	}{
		{nil, "identity", true},
		{[]string{""}, "identity", true},
		{[]string{" identity "}, "identity", true},
		{[]string{"GZip"}, "gzip", true},
		{[]string{"deflate"}, "deflate", true},
		{[]string{"br"}, "br", true},
		{[]string{"zstd"}, "", false},
		{[]string{"gzip, br"}, "", false},
		{[]string{"identity", "gzip"}, "", false},
	} {
		name, valid := contentEncoding(test.values...)
		if valid != test.valid || valid && name != test.name || identityEncoding(test.values...) != (test.valid && test.name == "identity") {
			t.Fatalf("encoding admission for %q: %q %v", test.values, name, valid)
		}
	}
}

func TestHTTPUnsupportedResponseBypass(t *testing.T) {
	for _, test := range []struct {
		name, path, mime, encoding string
	}{
		{"json_watch", "get_watch", "application/json", "identity"},
		{"player_zstd", "player", "application/json", "zstd"},
		{"player_multiple_encodings", "player", "application/json", "gzip"},
		{"ad_break_stacked", "player/ad_break", "application/json", "gzip, br"},
		{"config_zstd", "config", "application/x-protobuf", "zstd"},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := []byte(`{"adThrottled":false}`)
			source := &countingReader{r: bytes.NewReader(input)}
			response := testResponse(input, test.mime)
			response.Body = io.NopCloser(source)
			response.Header.Set("Content-Encoding", test.encoding)
			if test.name == "player_multiple_encodings" {
				response.Header.Add("Content-Encoding", "br")
			}
			headers := response.Header.Clone()
			budget := membuffer.NewBudget(128 << 20)
			p := &youtube{budget: budget, keys: newKeyState()}
			defer p.keys.Close()
			r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://youtubei.googleapis.com/youtubei/v1/"+test.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			result, err := p.Wrap(testFlow, func(e *plugin.Exchange) (*plugin.Response, error) {
				return e.NewResponse(response), nil
			})(&plugin.Exchange{Request: plugin.NewRequest(r, budget)})
			if err != nil {
				t.Fatal(err)
			}
			wire := takeResponse(t, result)
			defer wire.Body.Close()
			if source.n != 0 {
				t.Error("unsupported response was read before delivery", source.n)
			}
			got, err := io.ReadAll(wire.Body)
			if err != nil || !bytes.Equal(got, input) || !reflect.DeepEqual(wire.Header, headers) {
				t.Fatal("unsupported response changed", err, wire.Header)
			}
			if budget.Status().Used != 0 || budget.Status().Peak != 0 {
				t.Fatal("unsupported response used body buffering", budget.Status())
			}
			op, want := opPlayer, unsupportedEncoding
			switch test.name {
			case "json_watch":
				op, want = opWatch, unsupportedResponse
			case "ad_break_stacked":
				op = opAdBreak
			case "config_zstd":
				op = opConfigRequest
			}
			assertOutcomes(t, &p.stats, op, map[outcome]uint64{want: 1})
			assertOutcomes(t, &p.stats, opConfig, nil)
		})
	}
}

func assertOutcomes(t *testing.T, stats *diagnostics, op operation, want map[outcome]uint64) {
	t.Helper()
	for result := range outcomeCount {
		if got := stats.counts[op][result].Load(); got != want[result] {
			t.Fatalf("%s/%s: %s=%d want=%d; report=%+v", operations[op].name, operations[op].unit, outcomeNames[result], got, want[result], stats.snapshot())
		}
	}
}

func diagnosticPlugin(t *testing.T, registry prometheus.Registerer) *youtube {
	t.Helper()
	configured, err := Configure(plugin.Spec{ID: "youtube", Type: "youtube", Config: &config_parser.Section{Name: "youtube"}})
	if err != nil {
		t.Fatal(err)
	}
	instance, err := configured.Build(t.Context(), plugin.RuntimeServices{BodyMemory: membuffer.NewBudget(maxWork), Metrics: registry})
	if err != nil {
		t.Fatal(err)
	}
	p := instance.(*youtube)
	t.Cleanup(func() { p.Close() })
	return p
}

func TestDiagnosticsReportAndMetrics(t *testing.T) {
	registry := prometheus.NewRegistry()
	p := diagnosticPlugin(t, registry)
	var writers sync.WaitGroup
	for range 8 {
		writers.Go(func() {
			for range 1000 {
				p.stats.record(opAdBreak, rewritten)
				p.stats.record(opUMP, notModified)
			}
		})
	}
	for range 20 {
		if _, err := json.Marshal(p.Report()); err != nil {
			t.Fatal(err)
		}
		if _, err := registry.Gather(); err != nil {
			t.Fatal(err)
		}
	}
	writers.Wait()
	p.stats.record(opConfigRequest, observing)
	p.stats.record(opConfig, keyObserved)
	assertOutcomes(t, &p.stats, opAdBreak, map[outcome]uint64{rewritten: 8000})
	assertOutcomes(t, &p.stats, opUMP, map[outcome]uint64{notModified: 8000})
	want := make(map[string]uint64)
	for _, op := range p.Report().(diagnosticReport).Operations {
		for _, result := range op.Outcomes {
			want[op.Operation+"/"+op.Unit+"/"+result.Outcome] = result.Count
		}
	}
	got := make(map[string]uint64)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "youtube_processing_total" {
			continue
		}
		for _, metric := range family.Metric {
			labels := make(map[string]string)
			for _, label := range metric.Label {
				labels[label.GetName()] = label.GetValue()
			}
			got[labels["operation"]+"/"+labels["unit"]+"/"+labels["outcome"]] = uint64(metric.Counter.GetValue())
		}
	}
	expected := map[string]uint64{
		"ad_break/request/rewritten":         8000,
		"ump/control_candidate/not_modified": 8000,
		"config/request/observing":           1,
		"config/observation/key_observed":    1,
	}
	if !reflect.DeepEqual(got, expected) || !reflect.DeepEqual(want, expected) {
		t.Fatal("Report and Prometheus disagree", got, want, expected)
	}
	if !reflect.DeepEqual(p.Report(), p.Report()) {
		t.Fatal("reporting changed diagnostic state")
	}
	seen := make(map[string]bool)
	for _, op := range operations {
		key := op.name + "/" + op.unit
		if op.name == "" || op.unit == "" || seen[key] {
			t.Fatal("invalid or duplicate diagnostic operation", op)
		}
		seen[key] = true
	}
	for _, name := range outcomeNames {
		if name == "" {
			t.Fatal("unnamed diagnostic outcome")
		}
	}
}

type diagnosticStates struct{ releases int }

func (s *diagnosticStates) Acquire(_ context.Context, _ string, create func() (io.Closer, error)) (io.Closer, func() error, error) {
	state, err := create()
	if err != nil {
		return nil, nil, err
	}
	return state, func() error { s.releases++; return state.Close() }, nil
}

func TestDiagnosticRegistrationFailure(t *testing.T) {
	registry := prometheus.NewRegistry()
	registry.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{Name: "youtube_processing_total", Help: "Conflicting descriptor for the fixture."}))
	states := new(diagnosticStates)
	configured, err := Configure(plugin.Spec{Config: &config_parser.Section{Name: "youtube"}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := configured.Build(t.Context(), plugin.RuntimeServices{BodyMemory: membuffer.NewBudget(maxWork), Metrics: registry, SharedStates: states})
	if err == nil || p != nil || states.releases != 1 {
		t.Fatal("registration failure retained a key-state lease", err, states.releases)
	}
	families, err := registry.Gather()
	if err != nil || len(families) != 1 || families[0].GetName() != "youtube_processing_total" {
		t.Fatal("failed registration published partial collectors", err, families)
	}
}

func TestDiagnosticRangeFailureAndPrivacy(t *testing.T) {
	for _, failure := range []error{errors.New("private-error-marker"), context.Canceled} {
		p := diagnosticPlugin(t, nil)
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://youtubei.googleapis.com/youtubei/v1/player/ad_break?secret=private-query-marker", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Range", "bytes=0-")
		r.Header.Set("Authorization", "private-auth-marker")
		result, err := p.Wrap(testFlow, func(*plugin.Exchange) (*plugin.Response, error) { return nil, failure })(
			&plugin.Exchange{Request: plugin.NewRequest(r, p.budget)})
		if result != nil || !errors.Is(err, failure) {
			t.Fatal("bypassed upstream failure was not preserved", err)
		}
		want := upstreamFailure
		if errors.Is(failure, context.Canceled) {
			want = canceled
		}
		assertOutcomes(t, &p.stats, opAdBreak, map[outcome]uint64{want: 1})
		report, err := json.Marshal(p.Report())
		if err != nil || bytes.Contains(report, []byte("private-")) || bytes.Contains(report, []byte("googleapis")) {
			t.Fatal("diagnostics exposed request or error contents", err)
		}
	}
}

func TestDiagnosticIncompleteConfiguration(t *testing.T) {
	for _, mode := range []string{"closed", "partial", "budget", "keyless", "malformed", "bad_gzip"} {
		t.Run(mode, func(t *testing.T) {
			p := diagnosticPlugin(t, nil)
			data := configFixture(testKey, []byte("key-id"), 3600)
			if mode == "keyless" {
				data = ytUint(99, 1)
			} else if mode == "malformed" || mode == "bad_gzip" {
				data = []byte{0xff}
			} else if mode == "budget" {
				p.budget = membuffer.NewBudget(1)
			}
			raw := testResponse(data, "application/x-protobuf")
			if mode == "bad_gzip" {
				raw.Header.Set("Content-Encoding", "gzip")
			}
			wire := execute(t, p, "https://youtubei.googleapis.com/youtubei/v1/config", nil, raw)
			assertOutcomes(t, &p.stats, opConfigRequest, map[outcome]uint64{observing: 1})
			assertOutcomes(t, &p.stats, opConfig, nil)
			if mode == "partial" {
				var one [1]byte
				if _, err := io.ReadFull(wire.Body, one[:]); err != nil {
					t.Fatal(err)
				}
			} else if mode != "closed" {
				got, err := io.ReadAll(wire.Body)
				if err != nil || !bytes.Equal(got, data) {
					t.Fatal("configuration observation changed the body", err)
				}
			}
			wire.Body.Close()
			var want map[outcome]uint64
			switch mode {
			case "keyless":
				want = map[outcome]uint64{unrecognized: 1}
			case "malformed", "bad_gzip":
				want = map[outcome]uint64{invalidData: 1}
			}
			assertOutcomes(t, &p.stats, opConfig, want)
			if p.budget.Status().Used != 0 {
				t.Fatal("observation retained body budget", p.budget.Status())
			}
		})
	}
}

func TestDiagnosticUMPUnits(t *testing.T) {
	h, d, _ := testOnesie(t, 25, 1, true)
	unchangedH, unchangedD, _ := testOnesie(t, 25, 1, false)
	control := ytJoin(frame(10, h), frame(11, d))
	input := ytJoin(control, frame(10, unchangedH), frame(11, unchangedD), frame(10, ytUint(1, 99)), frame(21, []byte("media")))
	for _, early := range []bool{false, true} {
		t.Run(fmt.Sprint("early_close=", early), func(t *testing.T) {
			budget := membuffer.NewBudget(maxWork)
			source := &countingReader{r: bytes.NewReader(input)}
			body := newUMPBody(t.Context(), io.NopCloser(source), budget, testKey)
			var stats diagnostics
			body.stats = &stats
			defer body.Close()
			assertOutcomes(t, &stats, opUMP, nil)
			var one [1]byte
			if _, err := io.ReadFull(body, one[:]); err != nil {
				t.Fatal(err)
			}
			assertOutcomes(t, &stats, opUMP, map[outcome]uint64{rewritten: 1})
			if source.n != int64(len(control)) {
				t.Fatal("diagnostics prefetched another control or media part", source.n)
			}
			want := map[outcome]uint64{rewritten: 1}
			if !early {
				if _, err := io.Copy(io.Discard, body); err != nil {
					t.Fatal(err)
				}
				want[notModified], want[unsupportedProfile] = 1, 1
			}
			body.Close()
			assertOutcomes(t, &stats, opUMP, want)
			if budget.Status().Used != 0 {
				t.Fatal("control diagnostics retained budget", budget.Status())
			}
		})
	}
}

func TestDiagnosticUMPFailures(t *testing.T) {
	h, d, _ := testOnesie(t, 25, 1, true)
	badAuth := bytes.Clone(d)
	signature, _, _ := fieldBytes(badAuth, 2)
	signature[0] ^= 1
	var unknownEncoding []byte
	if err := walkFields(d, func(f wireField) error {
		if f.number == 4 {
			unknownEncoding = append(unknownEncoding, ytUint(4, 99)...)
		} else {
			unknownEncoding = append(unknownEncoding, f.raw...)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		input   []byte
		budget  int64
		outcome outcome
		readErr error
	}{
		{"authentication", ytJoin(frame(10, h), frame(11, badAuth)), maxWork, authenticationFailed, nil},
		{"encoding", ytJoin(frame(10, h), frame(11, unknownEncoding)), maxWork, unsupportedEncoding, nil},
		{"header_limit", frame(10, bytes.Repeat([]byte{1}, maxHeader+1)), maxWork, sizeLimit, nil},
		{"invalid_header", ytJoin(frame(10, []byte{0xff}), frame(11, d)), maxWork, invalidData, nil},
		{"truncated", ytJoin(frame(10, h), frame(11, d))[:len(frame(10, h))+len(frame(11, d))-1], maxWork, readFailure, io.ErrUnexpectedEOF},
		{"budget", ytJoin(frame(10, h), frame(11, d)), 1, budgetExhausted, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			budget := membuffer.NewBudget(test.budget)
			body := newUMPBody(t.Context(), io.NopCloser(bytes.NewReader(test.input)), budget, testKey)
			var stats diagnostics
			body.stats = &stats
			got, err := io.ReadAll(body)
			body.Close()
			if !errors.Is(err, test.readErr) || !bytes.Equal(got, test.input) {
				t.Fatal("diagnostics changed failure replay", err)
			}
			assertOutcomes(t, &stats, opUMP, map[outcome]uint64{test.outcome: 1})
			if budget.Status().Used != 0 {
				t.Fatal("failure retained body budget", budget.Status())
			}
		})
	}
}

func TestDiagnosticUMPInterruptedControl(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	budget := membuffer.NewBudget(maxWork)
	body := newUMPBody(t.Context(), reader, budget, testKey)
	defer body.Close()
	var stats diagnostics
	body.stats = &stats
	done := make(chan struct{})
	go func() {
		defer close(done)
		var one [1]byte
		_, _ = body.Read(one[:])
	}()
	prefix := appendUMPInt(nil, 10)
	prefix = appendUMPInt(prefix, 2)
	prefix = append(prefix, 0x08)
	if _, err := writer.Write(prefix); err != nil {
		t.Fatal(err)
	}
	body.Close()
	awaitLatency(t, done, "interrupted control read")
	assertOutcomes(t, &stats, opUMP, map[outcome]uint64{canceled: 1})
	if budget.Status().Used != 0 {
		t.Fatal("interrupted control retained budget", budget.Status())
	}
}
