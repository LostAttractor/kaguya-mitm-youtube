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
	"slices"
	"sync"
	"testing"

	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/component/plugin/plugintest"
	"github.com/LostAttractor/kaguya/pkg/config_parser"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"github.com/prometheus/client_golang/prometheus"
)

func newTestYouTube(budget *membuffer.Budget) *youtube {
	return &youtube{
		budget: budget,
		keys:   newKeyState(),
		stats:  diagnostics{outcomes: plugin.NewOutcomeRecorder()},
	}
}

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
			p := newTestYouTube(budget)
			defer p.keys.Close()
			r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://youtubei.googleapis.com/youtubei/v1/"+test.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			ex := &plugin.HTTPExchange{Request: plugin.NewHTTPRequest(r, budget), Flow: testFlow}
			result, err := p.handle(t.Context(), ex, func(_ context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
				return e.NewResponse(response), nil
			})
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
	got := make(map[string]uint64)
	if stats != nil && stats.outcomes != nil {
		for _, entry := range stats.outcomes.Snapshot() {
			if entry.Operation == operations[op].key {
				got[entry.Outcome] = entry.Count
			}
		}
	}
	for result := range outcomeCount {
		name := outcomeNames[result]
		if got[name] != want[result] {
			t.Fatalf("%s/%s: %s=%d want=%d; snapshot=%+v", operations[op].name, operations[op].unit, name, got[name], want[result], stats.outcomes.Snapshot())
		}
	}
}

func diagnosticPlugin(t *testing.T, registry prometheus.Registerer) (*youtube, *plugin.Instance) {
	t.Helper()
	configured, err := Configure(plugin.Spec{ID: "youtube", Type: "youtube", Config: &config_parser.Section{Name: "youtube"}})
	if err != nil {
		t.Fatal(err)
	}
	outcomes := plugin.NewOutcomeRecorder()
	inst, err := configured.BuildFunc()(t.Context(), plugin.RuntimeServices{
		BodyMemory: membuffer.NewBudget(maxWork),
		Metrics:    registry,
		Outcomes:   outcomes,
	})
	if err != nil {
		t.Fatal(err)
	}
	if registry != nil {
		if err := registry.Register(outcomes); err != nil {
			_ = inst.Close()
			t.Fatal(err)
		}
		if inst.Metrics != nil {
			if err := registry.Register(inst.Metrics); err != nil {
				_ = inst.Close()
				t.Fatal(err)
			}
		}
	}
	p, ok := plugin.InstanceState[*youtube](inst)
	if !ok {
		t.Fatal("missing youtube state")
	}
	t.Cleanup(func() { _ = inst.Close() })
	return p, inst
}

func TestDiagnosticsOutcomesAndMetrics(t *testing.T) {
	registry := prometheus.NewRegistry()
	p, inst := diagnosticPlugin(t, registry)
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
		if _, err := json.Marshal(inst.Report()); err != nil {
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
	for _, entry := range p.stats.outcomes.Snapshot() {
		want[entry.Operation+"/"+entry.Outcome] = entry.Count
	}
	got := make(map[string]uint64)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "operations_total" {
			continue
		}
		for _, metric := range family.Metric {
			labels := make(map[string]string)
			for _, label := range metric.Label {
				labels[label.GetName()] = label.GetValue()
			}
			got[labels["operation"]+"/"+labels["outcome"]] = uint64(metric.Counter.GetValue())
		}
	}
	expected := map[string]uint64{
		"ad_break/rewritten":              8000,
		"ump/not_modified":                8000,
		"config/observing":                1,
		"config_observation/key_observed": 1,
	}
	if !reflect.DeepEqual(got, expected) || !reflect.DeepEqual(want, expected) {
		t.Fatal("Outcomes snapshot and Prometheus disagree", got, want, expected)
	}
	if inst.Health == nil || inst.Health().State != plugin.HealthHealthy {
		t.Fatalf("unexpected health: %+v", inst.Health())
	}
	if !reflect.DeepEqual(inst.Report(), inst.Report()) {
		t.Fatal("reporting changed diagnostic state")
	}
	seen := make(map[string]bool)
	for _, op := range operations {
		if op.key == "" || op.name == "" || op.unit == "" || seen[op.key] {
			t.Fatal("invalid or duplicate diagnostic operation", op)
		}
		seen[op.key] = true
	}
	for _, name := range outcomeNames {
		if name == "" {
			t.Fatal("unnamed diagnostic outcome")
		}
	}
}

func TestDiagnosticRangeFailureAndPrivacy(t *testing.T) {
	for _, failure := range []error{errors.New("private-error-marker"), context.Canceled} {
		p, inst := diagnosticPlugin(t, nil)
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://youtubei.googleapis.com/youtubei/v1/player/ad_break?secret=private-query-marker", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Range", "bytes=0-")
		r.Header.Set("Authorization", "private-auth-marker")
		ex := plugintest.NewHTTPExchange(r, p.budget)
		ex.Flow = testFlow
		res, err := plugintest.RunHTTP(t.Context(), inst, ex, func(context.Context, *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
			return nil, failure
		})
		if !errors.Is(err, failure) {
			t.Fatal("bypassed upstream failure was not preserved", err)
		}
		want := upstreamFailure
		if errors.Is(failure, context.Canceled) {
			want = canceled
		}
		assertOutcomes(t, &p.stats, opAdBreak, map[outcome]uint64{want: 1})
		if res.Trace.Rule != "ad_break" || res.Trace.Outcome != outcomeNames[want] {
			t.Fatalf("unexpected trace: %+v", res.Trace)
		}
		report, err := json.Marshal(inst.Report())
		if err != nil || bytes.Contains(report, []byte("private-")) || bytes.Contains(report, []byte("googleapis")) {
			t.Fatal("diagnostics exposed request or error contents", err)
		}
		traceJSON, err := json.Marshal(res.Trace)
		if err != nil || bytes.Contains(traceJSON, []byte("private-")) {
			t.Fatal("trace exposed private request or error contents", err, string(traceJSON))
		}
	}
}

func TestTraceRecorderAttribution(t *testing.T) {
	p, inst := diagnosticPlugin(t, nil)
	keyIDBytes := []byte("super-secret-encrypted-key-id")

	for _, tc := range []struct {
		name, path, mime string
		body             []byte
		rule, outcome    string
		reason           string
		attrKey, attrVal string
		wantEvent        string
		forbidBytes      []byte
	}{
		{"player", "/youtubei/v1/player", "application/x-protobuf", ytPlayer(ytPlacement()), "player", "rewritten", "player_rewritten", "format", "protobuf", "player_rewritten", nil},
		{"tracking_only", "/youtubei/v1/player", "application/json", []byte("{" + ytJSONGuard + `,"playbackTracking":{"pageadViewthroughconversion":{}}}`), "player", "rewritten", "player_rewritten", "format", "json", "player_rewritten", nil},
		{"ad_break", "/youtubei/v1/player/ad_break", "application/json", []byte(`{"adThrottled":false}`), "ad_break", "rewritten", "ad_throttled_enabled", "", "", "", nil},
		{"config", "/youtubei/v1/config", "application/x-protobuf", configFixture(testKey, keyIDBytes, 3600), "config", "observing", "", "mode", "passive_observe", "", keyIDBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://youtubei.googleapis.com"+tc.path, nil)
			ex := plugintest.NewHTTPExchange(req, p.budget)
			ex.Flow = testFlow
			res, err := plugintest.RunHTTP(t.Context(), inst, ex, func(_ context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
				return e.NewResponse(testResponse(tc.body, tc.mime)), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Trace.Rule != tc.rule || res.Trace.Outcome != tc.outcome || (tc.reason != "" && res.Trace.Reason != tc.reason) {
				t.Fatalf("unexpected %s trace: %+v", tc.name, res.Trace)
			}
			if tc.attrKey != "" && res.Trace.Attributes[tc.attrKey] != tc.attrVal {
				t.Fatalf("%s attr %s = %q, want %q", tc.name, tc.attrKey, res.Trace.Attributes[tc.attrKey], tc.attrVal)
			}
			if tc.wantEvent != "" && !slices.ContainsFunc(res.Trace.Events, func(ev plugin.TraceEvent) bool { return ev.Name == tc.wantEvent }) {
				t.Fatalf("missing %s event: %+v", tc.wantEvent, res.Trace.Events)
			}
			if len(tc.forbidBytes) > 0 {
				if raw, _ := json.Marshal(res.Trace); bytes.Contains(raw, tc.forbidBytes) {
					t.Fatalf("%s trace leaked key material: %s", tc.name, raw)
				}
			}
		})
	}

	// Warm initplayback records streaming delivery + ump_transform_installed + streaming UMP events.
	h, d, _ := testOnesie(t, 25, 1, true)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://rr1.googlevideo.com/initplayback", bytes.NewReader(ytBytes(3, ytBytes(5, keyIDBytes))))
	reqObj, forward := plugin.NewHostHTTPRequest(req, plugin.HTTPRequestOptions{Budget: p.budget})
	tr := plugin.NewTraceRecorder()
	initEx := (&plugin.HTTPExchange{Request: reqObj, Flow: testFlow}).WithStep("*.googlevideo.com", nil, tr)
	out, err := inst.HTTP(t.Context(), initEx, func(_ context.Context, e *plugin.HTTPExchange) (*plugin.HTTPResponse, error) {
		wire := forwardRequest(t, forward)
		_, _ = io.Copy(io.Discard, wire.Body)
		_ = wire.Body.Close()
		return e.NewResponse(testResponse(ytJoin(frame(10, h), frame(11, d), frame(21, []byte("media"))), "application/vnd.yt-ump")), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wire := takeResponse(t, out)
	_, _ = io.Copy(io.Discard, wire.Body)
	_ = wire.Body.Close()
	snap := tr.Snapshot()
	if snap.Rule != "initplayback" || snap.Outcome != "streaming" || snap.Attributes["delivery"] != "streaming" {
		t.Fatalf("unexpected initplayback trace: %+v", snap)
	}
	for _, wantEvent := range []string{"ump_transform_installed", "ump_rewritten", "ump_first_media_payload"} {
		if !slices.ContainsFunc(snap.Events, func(ev plugin.TraceEvent) bool { return ev.Name == wantEvent }) {
			t.Fatalf("missing %q event in initplayback trace: %+v", wantEvent, snap.Events)
		}
	}
	if len(p.stats.outcomes.Snapshot()) == 0 {
		t.Fatal("expected recorded outcomes")
	}
}

func TestDiagnosticIncompleteConfiguration(t *testing.T) {
	for _, mode := range []string{"closed", "partial", "budget", "keyless", "malformed", "bad_gzip"} {
		t.Run(mode, func(t *testing.T) {
			p, _ := diagnosticPlugin(t, nil)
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
			stats := diagnostics{outcomes: plugin.NewOutcomeRecorder()}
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
			stats := diagnostics{outcomes: plugin.NewOutcomeRecorder()}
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
	stats := diagnostics{outcomes: plugin.NewOutcomeRecorder()}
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
