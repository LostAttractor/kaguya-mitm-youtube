// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"google.golang.org/protobuf/encoding/protowire"
)

func ytWorkspace(t testing.TB, limit int64) *workspace {
	t.Helper()
	w := &workspace{ctx: t.Context(), budget: membuffer.NewBudget(limit)}
	t.Cleanup(w.close)
	return w
}

func ytPlayer(fields ...[]byte) []byte {
	base := ytJoin(
		ytBytes(2, ytUint(1, 0)),
		ytBytes(11, ytBytes(1, []byte("abcdefgh_-1"))),
		ytBytes(4, ytBytes(2, ytUint(1, 18))),
	)
	return append(base, ytJoin(fields...)...)
}

func ytPlacement() []byte { return ytBytes(7, ytBytes(84813246, ytUint(1, 1))) }
func ytSlot() []byte      { return ytBytes(68, ytBytes(424701016, ytUint(1, 1))) }

func TestPlayerWireTargetedRemoval(t *testing.T) {
	unknown := []byte{0xa0, 0x06, 0x81, 0x00}
	nested := ytBytes(99, ytJoin(ytPlacement(), ytSlot(), ytBytes(9, ytBytes(18, nil))))
	trackingKeep := ytJoin(ytBytes(1, ytBytes(1, []byte("https://example.test/pagead/keep"))), ytBytes(19, ytBytes(18, ytUint(1, 1))))
	tracking := ytBytes(9, ytJoin(trackingKeep, ytBytes(18, ytBytes(1, []byte("https://example.test/opaque")))))
	data := ytPlayer(unknown, ytPlacement(), nested, tracking, ytSlot(), ytPlacement())
	original := bytes.Clone(data)
	want := ytPlayer(unknown, nested, ytBytes(9, trackingKeep))
	out, changed, err := rewriteMessage(data, kindPlayer, false, ytWorkspace(t, maxWork))
	if err != nil || !changed || !bytes.Equal(out, want) || !bytes.Equal(data, original) {
		t.Fatalf("rewrite = %x, %v, %v; want %x", out, changed, err, want)
	}
}

func TestPlayerWireConservativeGuard(t *testing.T) {
	cases := map[string][]byte{
		"no_ads":          ytPlayer(ytBytes(99, []byte{0})),
		"no_context":      ytPlacement(),
		"empty_ads":       ytPlayer(ytBytes(7, nil), ytBytes(68, nil)),
		"wrong_renderer":  ytPlayer(ytBytes(7, ytBytes(424701016, nil)), ytBytes(68, ytBytes(84813246, nil))),
		"missing_formats": ytJoin(ytBytes(2, ytUint(1, 2)), ytBytes(11, ytBytes(1, []byte("abcdefgh_-1"))), ytBytes(4, ytUint(1, 1)), ytPlacement()),
		"empty_formats":   ytJoin(ytBytes(11, ytBytes(1, []byte("abcdefgh_-1"))), ytBytes(4, ytBytes(2, nil)), ytPlacement()),
		"bad_video_id":    ytJoin(ytBytes(11, ytBytes(1, []byte("not an id"))), ytBytes(4, ytBytes(2, ytUint(1, 18))), ytPlacement()),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			out, changed, err := rewriteMessage(data, kindPlayer, false, ytWorkspace(t, maxWork))
			if err != nil || changed || !bytes.Equal(out, data) || len(out) != 0 && &out[0] != &data[0] {
				t.Fatalf("unexpected rewrite = %x, %v, %v", out, changed, err)
			}
		})
	}
	t.Run("status_without_assumed_enum", func(t *testing.T) {
		data := ytJoin(ytBytes(2, ytBytes(1, []byte("OK"))), ytBytes(11, ytBytes(1, []byte("abcdefgh_-1"))), ytBytes(4, ytBytes(3, ytUint(1, 140))))
		out, changed, err := rewriteMessage(ytJoin(data, ytPlacement()), kindPlayer, false, ytWorkspace(t, maxWork))
		if err != nil || !changed || !bytes.Equal(out, data) {
			t.Fatalf("status guard = %x, %v, %v", out, changed, err)
		}
	})
}

func TestPlayerWireRejectsAmbiguity(t *testing.T) {
	cases := map[string][]byte{
		"bad_wire":            ytJoin(ytPlayer(ytPlacement()), []byte{0}),
		"duplicate_details":   ytPlayer(ytBytes(11, nil), ytPlacement()),
		"duplicate_id":        ytJoin(ytBytes(11, ytJoin(ytBytes(1, []byte("abcdefgh_-1")), ytBytes(1, []byte("abcdefgh_-2")))), ytBytes(4, ytBytes(2, ytUint(1, 18))), ytPlacement()),
		"duplicate_stream":    ytPlayer(ytBytes(4, nil), ytPlacement()),
		"duplicate_tracking":  ytPlayer(ytBytes(9, nil), ytBytes(9, nil)),
		"duplicate_pixel":     ytPlayer(ytBytes(9, ytJoin(ytBytes(18, nil), ytBytes(18, nil)))),
		"duplicate_renderer":  ytPlayer(ytBytes(7, ytJoin(ytBytes(84813246, nil), ytBytes(84813246, nil)))),
		"wrong_ad_type":       ytPlayer(ytUint(7, 1)),
		"wrong_renderer_type": ytPlayer(ytBytes(68, ytUint(424701016, 1))),
		"wrong_tracking_type": ytPlayer(ytBytes(9, ytUint(18, 1))),
		"bad_renderer":        ytPlayer(ytBytes(7, ytBytes(84813246, []byte{0}))),
		"bad_pixel":           ytPlayer(ytBytes(9, ytBytes(18, []byte{0}))),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			out, changed, err := rewriteMessage(data, kindPlayer, false, ytWorkspace(t, maxWork))
			if err == nil || changed || out != nil {
				t.Fatalf("accepted ambiguous player = %x, %v, %v", out, changed, err)
			}
		})
	}
}

func TestWatchWire(t *testing.T) {
	for _, kind := range []messageKind{kindWatch, kindOnesieWatch} {
		t.Run(map[messageKind]string{kindWatch: "watch", kindOnesieWatch: "onesie"}[kind], func(t *testing.T) {
			number, other := protowire.Number(1), protowire.Number(4)
			if kind == kindOnesieWatch {
				number, other = other, number
			}
			unknown := []byte{0xa0, 0x06, 0x81, 0x00}
			contents := ytJoin(unknown, ytBytes(2, ytPlayer(ytPlacement(), ytSlot())), ytBytes(3, ytPlacement()))
			clean := ytJoin(unknown, ytBytes(2, ytPlayer()), ytBytes(3, ytPlacement()))
			foreign := ytBytes(other, contents)
			data := ytJoin(foreign, ytBytes(number, contents), unknown, ytBytes(number, contents))
			want := ytJoin(foreign, ytBytes(number, clean), unknown, ytBytes(number, clean))
			out, changed, err := rewriteMessage(data, kind, false, ytWorkspace(t, maxWork))
			if err != nil || !changed || !bytes.Equal(out, want) {
				t.Fatalf("watch = %x, %v, %v; want %x", out, changed, err, want)
			}
			out, changed, err = rewriteMessage(foreign, kind, false, ytWorkspace(t, maxWork))
			if err != nil || changed || !bytes.Equal(out, foreign) {
				t.Fatalf("mixed wrapper = %x, %v, %v", out, changed, err)
			}
			for _, invalid := range [][]byte{ytBytes(number, []byte{0}), ytUint(number, 1), ytBytes(number, ytJoin(ytBytes(2, ytPlayer()), ytBytes(2, ytPlayer())))} {
				out, changed, err := rewriteMessage(invalid, kind, false, ytWorkspace(t, maxWork))
				if err == nil || changed || out != nil {
					t.Fatalf("accepted bad watch = %x, %v, %v", out, changed, err)
				}
			}
		})
	}
}

const ytJSONGuard = `"playabilityStatus":{"status":"OK"},"videoDetails":{"videoId":"abcdefgh_-1"},"streamingData":{"formats":[{"itag":18}]}`

func TestPlayerJSONRemovalPositions(t *testing.T) {
	ad, slot := `"adPlacements":[{}]`, `"adSlots":[{}]`
	keep := `"unknown":{"adPlacements":[{}],"adSlots":[{}],"pageadViewthroughconversion":{"x":1}}`
	tracking := `"playbackTracking":{"keep":{"baseUrl":"https://example.test/pagead/keep"},"pageadViewthroughconversion":{"baseUrl":"https://example.test/opaque"}}`
	cleanTracking := `"playbackTracking":{"keep":{"baseUrl":"https://example.test/pagead/keep"}}`
	cases := []struct{ in, want string }{
		{ad + "," + slot + "," + ytJSONGuard, ytJSONGuard},
		{ytJSONGuard + "," + ad + "," + slot, ytJSONGuard},
		{ytJSONGuard + "," + ad + "," + slot + "," + keep, ytJSONGuard + "," + keep},
		{ad + "," + ytJSONGuard + "," + slot, ytJSONGuard},
		{slot + "," + ytJSONGuard + "," + ad + "," + keep, ytJSONGuard + "," + keep},
		{ytJSONGuard + "," + tracking + "," + ad + "," + slot, ytJSONGuard + "," + cleanTracking},
		{ad + "," + tracking + "," + slot + "," + ytJSONGuard, cleanTracking + "," + ytJSONGuard},
		{ytJSONGuard + `,"playbackTracking":{"pageadViewthroughconversion":{}}`, ytJSONGuard + `,"playbackTracking":{}`},
		{ytJSONGuard + `,"playbackTracking":{"pageadViewthroughconversion":{},"a":1}`, ytJSONGuard + `,"playbackTracking":{"a":1}`},
		{ytJSONGuard + `,"playbackTracking":{"a":1,"pageadViewthroughconversion":{},"b":2}`, ytJSONGuard + `,"playbackTracking":{"a":1,"b":2}`},
	}
	for _, tc := range cases {
		data, want := []byte("{"+tc.in+"}"), []byte("{"+tc.want+"}")
		out, changed, err := rewriteMessage(data, kindPlayer, true, ytWorkspace(t, maxWork))
		if err != nil || !changed || !bytes.Equal(out, want) || !jsontext.Value(out).IsValid() {
			t.Errorf("rewrite %s = %s, %v, %v; want %s", data, out, changed, err, want)
		}
	}
}

func TestPlayerJSONPreservesRepresentation(t *testing.T) {
	unknown := `"unknown" : {"n":1.2300e+02,"s":"a\/b","adPlacements":[{}]}`
	data := []byte("{\n\t" + ytJSONGuard + ",\n " + unknown + ",\n \"adPlacements\" : [{}]\n}\n")
	out, changed, err := rewriteMessage(data, kindPlayer, true, ytWorkspace(t, maxWork))
	if err != nil || !changed || !bytes.Contains(out, []byte(unknown)) || !jsontext.Value(out).IsValid() {
		t.Fatalf("representation = %s, %v, %v", out, changed, err)
	}
	for _, unchanged := range []string{
		" \n{" + ytJSONGuard + ", " + unknown + "}\t ",
		"{" + ytJSONGuard + `,"adPlacements":[],"adSlots":[]}`,
		`{"adPlacements":[{}],"unknown":"/pagead/"}`,
		strings.ReplaceAll("{"+ytJSONGuard+`,"adPlacements":[{}]}`, `"OK"`, `"ERROR"`),
		strings.ReplaceAll("{"+ytJSONGuard+`,"adPlacements":[{}]}`, `[{"itag":18}]`, `[]`),
		`{"videoDetails":{"videoId":"abcdefgh_-1"},"streamingData":{"formats":[]},"adPlacements":[{}]}`,
	} {
		data := []byte(unchanged)
		out, changed, err := rewriteMessage(data, kindPlayer, true, ytWorkspace(t, maxWork))
		if err != nil || changed || !bytes.Equal(out, data) || &out[0] != &data[0] {
			t.Errorf("unchanged = %s, %v, %v", out, changed, err)
		}
	}
	for _, kind := range []messageKind{kindWatch, kindOnesieWatch} {
		data := []byte(`{"contents":[{"player":{` + ytJSONGuard + `,"adPlacements":[{}]}}]}`)
		out, changed, err := rewriteMessage(data, kind, true, ytWorkspace(t, maxWork))
		if err != nil || changed || !bytes.Equal(out, data) {
			t.Fatalf("guessed Watch JSON = %s, %v, %v", out, changed, err)
		}
	}
}

func TestPlayerJSONRejectsAmbiguity(t *testing.T) {
	for _, data := range []string{
		"{" + ytJSONGuard + `,"adPlacements":[{}],"adPlacements":[]}`,
		`{"playabilityStatus":{"status":"OK","status":"ERROR"}}`,
		"{" + ytJSONGuard + `,"videoDetails":{"videoId":"abcdefgh_-2"}}`,
		`{"unknown":{"duplicate":1,"duplicate":2}}`,
		strings.ReplaceAll("{"+ytJSONGuard+`,"adPlacements":[{}]}`, `{"status":"OK"}`, `"ERROR"`),
		strings.ReplaceAll("{"+ytJSONGuard+`,"adPlacements":[{}]}`, `[{"itag":18}]`, `{"itag":18}`),
		strings.ReplaceAll("{"+ytJSONGuard+`,"adPlacements":[{}]}`, `[{"itag":18}]`, `[null]`),
		"{" + ytJSONGuard + `,"playbackTracking":3,"adPlacements":[{}]}`,
		"{" + ytJSONGuard + `,"adPlacements":[{}],}`,
		"{" + ytJSONGuard + `,"adPlacements":[{}]} {}`,
		strings.Repeat("[", 66) + "0" + strings.Repeat("]", 66),
		`{"bad":"` + string([]byte{0xff}) + `"}`,
		`{"unfinished":`,
		``,
	} {
		out, changed, err := rewriteMessage([]byte(data), kindPlayer, true, ytWorkspace(t, maxWork))
		if err == nil || changed || out != nil {
			t.Errorf("accepted ambiguous JSON %q = %s, %v, %v", data, out, changed, err)
		}
	}
}

func TestRewriteMessageBudgetAndCancellation(t *testing.T) {
	for _, jsonBody := range []bool{false, true} {
		data := ytPlayer(ytPlacement())
		if jsonBody {
			data = []byte("{" + ytJSONGuard + `,"adPlacements":[{}]}`)
		}
		original := bytes.Clone(data)
		out, changed, err := rewriteMessage(data, kindPlayer, jsonBody, ytWorkspace(t, 1))
		if err == nil || changed || out != nil || !bytes.Equal(data, original) {
			t.Fatalf("budget = %x, %v, %v", out, changed, err)
		}
		w := ytWorkspace(t, maxWork)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		w.ctx = ctx
		out, changed, err = rewriteMessage(data, kindPlayer, jsonBody, w)
		if err == nil || changed || out != nil {
			t.Fatalf("cancellation = %x, %v, %v", out, changed, err)
		}
	}
}

func TestPlayerJSONEscapedKeysAndWhitespace(t *testing.T) {
	escapedAd := `"` + string(rune(92)) + `u0061dPlacements"`
	data := []byte("{\n " + escapedAd + " : [{}] , \n \"adSlots\" : [{}] , \n " + ytJSONGuard + "\n }")
	out, changed, err := rewriteMessage(data, kindPlayer, true, ytWorkspace(t, maxWork))
	if err != nil || !changed || !jsontext.Value(out).IsValid() || bytes.Contains(out, []byte("Placements")) || bytes.Contains(out, []byte("adSlots")) {
		t.Fatalf("escaped keys = %s, %v, %v", out, changed, err)
	}
	data = []byte("{" + ytJSONGuard + "," + escapedAd + `:[{}],"adPlacements":[]}`)
	out, changed, err = rewriteMessage(data, kindPlayer, true, ytWorkspace(t, maxWork))
	if err == nil || changed || out != nil {
		t.Fatalf("accepted escaped duplicate = %s, %v, %v", out, changed, err)
	}
	data = []byte("{\n " + ytJSONGuard + " ,\n \"adPlacements\" : [{}] ,\n \"adSlots\" : [{}] \n}")
	out, changed, err = rewriteMessage(data, kindPlayer, true, ytWorkspace(t, maxWork))
	if err != nil || !changed || !jsontext.Value(out).IsValid() || !bytes.Contains(out, []byte(ytJSONGuard)) {
		t.Fatalf("trailing removal = %s, %v, %v", out, changed, err)
	}
}

func TestRewriteMessageLimits(t *testing.T) {
	tooLarge := make([]byte, maxBody+1)
	for _, jsonBody := range []bool{false, true} {
		out, changed, err := rewriteMessage(tooLarge, kindPlayer, jsonBody, ytWorkspace(t, maxWork))
		if err == nil || changed || out != nil {
			t.Fatalf("accepted oversized message: %v, %v", changed, err)
		}
	}
	if out, changed, err := rewriteMessage(nil, messageKind(255), false, ytWorkspace(t, maxWork)); err == nil || changed || out != nil {
		t.Fatalf("accepted unknown kind: %v, %v", changed, err)
	}
	data := []byte("{" + ytJSONGuard + `,"adPlacements":[{}]}`)
	w := ytWorkspace(t, int64(len(data))*16+64<<10+memoryOverhead)
	out, changed, err := rewriteMessage(data, kindPlayer, true, w)
	if err == nil || changed || out != nil || w.used == 0 {
		t.Fatalf("output budget failure: %v, %v; used=%d", changed, err, w.used)
	}
	w.close()
	if used := w.budget.Status().Used; used != 0 {
		t.Fatalf("workspace leaked %d bytes", used)
	}
}

func FuzzRewriteMessage(f *testing.F) {
	f.Add(ytPlayer(ytPlacement(), ytSlot()), uint8(kindPlayer), false)
	f.Add(ytBytes(1, ytBytes(2, ytPlayer(ytPlacement()))), uint8(kindWatch), false)
	f.Add(ytBytes(4, ytBytes(2, ytPlayer(ytSlot()))), uint8(kindOnesieWatch), false)
	f.Add([]byte("{"+ytJSONGuard+`,"adPlacements":[{}],"adSlots":[{}]}`), uint8(kindPlayer), true)
	f.Add([]byte(`{"unknown":{"duplicate":1,"duplicate":2}}`), uint8(kindPlayer), true)
	f.Fuzz(func(t *testing.T, data []byte, kindByte uint8, jsonBody bool) {
		if len(data) > 64<<10 {
			return
		}
		kind := messageKind(kindByte % 3)
		original := bytes.Clone(data)
		out, changed, err := rewriteMessage(data, kind, jsonBody, ytWorkspace(t, maxWork))
		if !bytes.Equal(data, original) {
			t.Fatal("modified source bytes")
		}
		if err != nil {
			if out != nil || changed {
				t.Fatalf("partial result on error: %x, %v, %v", out, changed, err)
			}
			return
		}
		if !changed && !bytes.Equal(out, data) {
			t.Fatal("unchanged result lost original bytes")
		}
		if jsonBody {
			if !jsontext.Value(out).IsValid() {
				t.Fatalf("invalid rewritten JSON %q", out)
			}
		} else if err := walkFields(out, nil); err != nil {
			t.Fatalf("invalid rewritten wire: %v", err)
		}
		second, again, err := rewriteMessage(out, kind, jsonBody, ytWorkspace(t, maxWork))
		if err != nil || again || !bytes.Equal(second, out) {
			t.Fatalf("rewrite is not idempotent: %v, %v", again, err)
		}
	})
}

func BenchmarkPlayer(b *testing.B) {
	for _, jsonBody := range []bool{false, true} {
		name, data := "wire", ytPlayer(ytPlacement(), ytSlot(), ytBytes(9, ytBytes(18, ytBytes(1, []byte("https://example.test/opaque")))))
		if jsonBody {
			name, data = "json", []byte("{"+ytJSONGuard+`,"adPlacements":[{}],"adSlots":[{}],"playbackTracking":{"pageadViewthroughconversion":{}}}`)
		}
		b.Run(name, func(b *testing.B) {
			budget := membuffer.NewBudget(maxWork)
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			for b.Loop() {
				w := &workspace{ctx: b.Context(), budget: budget}
				_, changed, err := rewriteMessage(data, kindPlayer, jsonBody, w)
				w.close()
				if err != nil || !changed {
					b.Fatalf("rewrite = %v, %v", changed, err)
				}
			}
		})
	}
}
