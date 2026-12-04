// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"

	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

func TestAdBreakJSON(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
		invalid           bool
	}{
		{"false", `{"adThrottled":false}`, `{"adThrottled":true}`, false},
		{"preserve", " {\n\"unknown\":false, \"ad\\u0054hrottled\" : false , \"adSlots\":[{}], \"n\":1e+03\n} \t", " {\n\"unknown\":false, \"ad\\u0054hrottled\" : true , \"adSlots\":[{}], \"n\":1e+03\n} \t", false},
		{"true", `{"adThrottled":true}`, "", false},
		{"missing", `{"adSlots":[{}]}`, "", false},
		{"nested", `{"other":{"adThrottled":false}}`, "", false},
		{"string", `{"adThrottled":"false"}`, "", false},
		{"number", `{"adThrottled":0}`, "", false},
		{"null", `{"adThrottled":null}`, "", false},
		{"object", `{"adThrottled":{"adThrottled":false}}`, "", false},
		{"array_value", `{"adThrottled":[false]}`, "", false},
		{"root_array", `[{"adThrottled":false}]`, "", true},
		{"root_null", `null`, "", true},
		{"duplicate", `{"adThrottled":false,"adThrottled":true}`, "", true},
		{"escaped_duplicate", "{\"adThrottled\":false,\"ad\\u0054hrottled\":false}", "", true},
		{"unknown_duplicate", `{"adThrottled":false,"x":{"a":1,"a":2}}`, "", true},
		{"truncated", `{"adThrottled":false`, "", true},
		{"trailing", `{"adThrottled":false}x`, "", true},
		{"second_document", `{"adThrottled":false}{}`, "", true},
		{"deep", `{"adThrottled":false,"x":` + strings.Repeat("[", 65) + "0" + strings.Repeat("]", 65) + "}", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(tc.input)
			out, changed, err := rewriteAdBreakJSON(data, ytWorkspace(t, maxWork))
			if string(data) != tc.input {
				t.Fatal("original body was modified")
			}
			if tc.invalid {
				if err == nil || changed || out != nil {
					t.Fatal("invalid document was committed", string(out), changed, err)
				}
				return
			}
			want := tc.want
			if want == "" {
				want = tc.input
			}
			if err != nil || string(out) != want || changed != (tc.want != "") {
				t.Fatal(string(out), changed, err)
			}
			again, changed, err := rewriteAdBreakJSON(out, ytWorkspace(t, maxWork))
			if err != nil || changed || !bytes.Equal(again, out) {
				t.Fatal("rewrite is not idempotent", changed, err)
			}
		})
	}
}

func TestAdBreakJSONLimits(t *testing.T) {
	data := []byte(`{"adThrottled":false}`)
	for _, limit := range []int64{1, int64(len(data))*16 + 64<<10 + memoryOverhead} {
		out, changed, err := rewriteAdBreakJSON(data, ytWorkspace(t, limit))
		if err == nil || changed || out != nil {
			t.Fatal("budget was ignored", limit, changed, err)
		}
	}
	if _, changed, err := rewriteAdBreakJSON(make([]byte, maxBody+1), ytWorkspace(t, maxWork)); err == nil || changed {
		t.Fatal("length limit was ignored")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := &workspace{ctx: ctx, budget: membuffer.NewBudget(maxWork)}
	defer w.close()
	if _, changed, err := rewriteAdBreakJSON(data, w); !errors.Is(err, context.Canceled) || changed || w.used != 0 {
		t.Fatal("cancellation was ignored", changed, err)
	}
}

func FuzzAdBreakJSON(f *testing.F) {
	f.Add([]byte(`{"adThrottled":false,"adSlots":[{}]}`))
	f.Add([]byte(`{"adThrottled":true}`))
	f.Add([]byte(`{"adThrottled":false,"nested":{"adThrottled":false}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			t.Skip()
		}
		original := bytes.Clone(data)
		w := ytWorkspace(t, 2<<20)
		t.Cleanup(func() {
			w.close()
			if w.budget.Status().Used != 0 {
				t.Fatal("budget was not released", w.budget.Status())
			}
		})
		out, changed, err := rewriteAdBreakJSON(data, w)
		if !bytes.Equal(data, original) || err != nil && changed {
			t.Fatal("rewrite is not atomic")
		}
		if !changed {
			if err == nil && !bytes.Equal(out, data) {
				t.Fatal("unchanged path re-encoded the body")
			}
			return
		}
		var before, after map[string]jsontext.Value
		if json.Unmarshal(data, &before) != nil || json.Unmarshal(out, &after) != nil || string(before["adThrottled"]) != "false" || string(after["adThrottled"]) != "true" || len(data) != len(out)+1 {
			t.Fatal("incorrect field rewrite")
		}
		i := 0
		for i < len(out) && data[i] == out[i] {
			i++
		}
		if i+5 > len(data) || i+4 > len(out) || string(data[i:i+5]) != "false" || string(out[i:i+4]) != "true" || !bytes.Equal(data[i+5:], out[i+4:]) {
			t.Fatal("bytes outside the target span were modified")
		}
		again, changed, err := rewriteAdBreakJSON(out, ytWorkspace(t, 2<<20))
		if err != nil || changed || !bytes.Equal(again, out) {
			t.Fatal("rewrite is not idempotent", changed, err)
		}
	})
}

func BenchmarkAdBreakJSON(b *testing.B) {
	for _, value := range []string{"false", "true"} {
		b.Run(value, func(b *testing.B) {
			data := []byte(`{"adThrottled":` + value + `,"adSlots":[{}]}`)
			budget := membuffer.NewBudget(maxWork)
			b.ReportAllocs()
			for b.Loop() {
				w := &workspace{ctx: b.Context(), budget: budget}
				_, _, err := rewriteAdBreakJSON(data, w)
				w.close()
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
