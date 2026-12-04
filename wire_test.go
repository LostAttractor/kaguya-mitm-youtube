// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"bytes"
	"errors"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func ytBytes(n protowire.Number, data []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, n, protowire.BytesType), data)
}

func ytUint(n protowire.Number, value uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, n, protowire.VarintType), value)
}

func ytJoin(fields ...[]byte) []byte { return bytes.Join(fields, nil) }

func TestWalkFields(t *testing.T) {
	fixed32 := protowire.AppendFixed32(protowire.AppendTag(nil, 3, protowire.Fixed32Type), 123)
	fixed64 := protowire.AppendFixed64(protowire.AppendTag(nil, 4, protowire.Fixed64Type), 456)
	fields := [][]byte{ytUint(1, 42), ytBytes(2, []byte("payload")), fixed32, fixed64, {0xa0, 0x06, 0x81, 0x00}}
	data := ytJoin(fields...)
	index := 0
	err := walkFields(data, func(f wireField) error {
		if !bytes.Equal(f.raw, fields[index]) {
			t.Fatalf("raw[%d] = %x", index, f.raw)
		}
		switch index {
		case 0:
			if f.number != 1 || f.typ != protowire.VarintType || f.value != 42 {
				t.Fatalf("varint = %+v", f)
			}
		case 1:
			if !bytes.Equal(f.data, []byte("payload")) {
				t.Fatalf("bytes = %q", f.data)
			}
		case 2, 3:
			if f.value != []uint64{123, 456}[index-2] {
				t.Fatalf("fixed value = %d", f.value)
			}
		}
		index++
		return nil
	})
	if err != nil || index != len(fields) {
		t.Fatalf("walk = %d, %v", index, err)
	}
}

func TestRejectBadWire(t *testing.T) {
	cases := [][]byte{
		{0}, {0x80}, {0x08, 0x80}, {0x0a, 2, 1}, {0x0a, 0x80},
		{0x0b, 0x0c}, {0x0c}, {0x0e}, {0x0f}, {0x0d, 1}, {0x09, 1},
		protowire.AppendVarint(nil, uint64(protowire.MaxValidNumber+1)<<3),
		{0x08, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 1},
	}
	for _, data := range cases {
		if err := walkFields(data, nil); err == nil {
			t.Errorf("accepted bad wire %x", data)
		}
	}
}

func TestSingularFields(t *testing.T) {
	if value, found, err := fieldBytes(ytBytes(1, []byte("x")), 1); err != nil || !found || string(value) != "x" {
		t.Fatalf("bytes = %q, %v, %v", value, found, err)
	}
	if value, found, err := fieldUint(ytUint(2, 99), 2); err != nil || !found || value != 99 {
		t.Fatalf("uint = %d, %v, %v", value, found, err)
	}
	if _, found, err := fieldBytes(ytUint(2, 99), 1); err != nil || found {
		t.Fatalf("missing = %v, %v", found, err)
	}
	for _, data := range [][]byte{ytUint(1, 1), ytJoin(ytBytes(1, nil), ytBytes(1, nil)), ytJoin(ytBytes(1, nil), []byte{0})} {
		if value, found, err := fieldBytes(data, 1); err == nil || found || value != nil {
			t.Errorf("accepted ambiguous bytes %x: %q, %v, %v", data, value, found, err)
		}
	}
	for _, data := range [][]byte{ytBytes(1, nil), ytJoin(ytUint(1, 1), ytUint(1, 2)), ytJoin(ytUint(1, 1), []byte{0})} {
		if value, found, err := fieldUint(data, 1); err == nil || found || value != 0 {
			t.Errorf("accepted ambiguous uint %x: %d, %v, %v", data, value, found, err)
		}
	}
}

func TestTransformWire(t *testing.T) {
	first, last := ytBytes(1, []byte("a")), []byte{0xa0, 0x06, 0x81, 0x00}
	data := ytJoin(first, ytUint(2, 7), last)
	t.Run("unchanged", func(t *testing.T) {
		w := ytWorkspace(t, maxWork)
		out, changed, err := transformWire(data, func(wireField) ([]byte, bool, error) { return []byte("ignored"), false, nil }, w)
		if err != nil || changed || !bytes.Equal(out, data) || &out[0] != &data[0] || w.used != 0 {
			t.Fatalf("unchanged = %x, %v, %v; used=%d", out, changed, err, w.used)
		}
	})
	t.Run("growth_and_single_callback", func(t *testing.T) {
		w := ytWorkspace(t, maxWork)
		calls := 0
		out, changed, err := transformWire(data, func(f wireField) ([]byte, bool, error) {
			calls++
			if f.number == 1 || f.number == 2 {
				return bytes.Repeat([]byte{byte(f.number)}, 128*int(f.number)), true, nil
			}
			return nil, false, nil
		}, w)
		want := ytJoin(ytBytes(1, bytes.Repeat([]byte{1}, 128)), ytBytes(2, bytes.Repeat([]byte{2}, 256)), last)
		if err != nil || !changed || !bytes.Equal(out, want) || calls != 3 {
			t.Fatalf("growth = %x, %v, %v; calls=%d", out, changed, err, calls)
		}
	})
	t.Run("delete_all", func(t *testing.T) {
		out, changed, err := transformWire(data, func(wireField) ([]byte, bool, error) { return nil, true, nil }, ytWorkspace(t, maxWork))
		if err != nil || !changed || len(out) != 0 {
			t.Fatalf("delete = %x, %v, %v", out, changed, err)
		}
	})
	t.Run("validate_before_callback", func(t *testing.T) {
		calls := 0
		out, changed, err := transformWire(ytJoin(data, []byte{0}), func(wireField) ([]byte, bool, error) { calls++; return nil, true, nil }, ytWorkspace(t, maxWork))
		if err == nil || changed || out != nil || calls != 0 {
			t.Fatalf("invalid = %x, %v, %v; calls=%d", out, changed, err, calls)
		}
	})
	t.Run("callback_error_is_atomic", func(t *testing.T) {
		wantErr := errors.New("test")
		out, changed, err := transformWire(data, func(f wireField) ([]byte, bool, error) {
			if f.number == 2 {
				return nil, false, wantErr
			}
			return nil, true, nil
		}, ytWorkspace(t, maxWork))
		if !errors.Is(err, wantErr) || changed || out != nil {
			t.Fatalf("error = %x, %v, %v", out, changed, err)
		}
	})
	t.Run("low_budget", func(t *testing.T) {
		out, changed, err := transformWire(data, func(wireField) ([]byte, bool, error) { return nil, true, nil }, ytWorkspace(t, 1))
		if err == nil || changed || out != nil {
			t.Fatalf("budget = %x, %v, %v", out, changed, err)
		}
	})
}

func TestTransformWireLimits(t *testing.T) {
	data := ytJoin(ytUint(1, 1), ytUint(2, 2))
	w := ytWorkspace(t, int64(len(data))+memoryOverhead)
	calls := 0
	out, changed, err := transformWire(data, func(f wireField) ([]byte, bool, error) {
		calls++
		if f.number == 1 {
			return nil, true, nil
		}
		return []byte("longer replacement"), true, nil
	}, w)
	if err == nil || changed || out != nil || calls != 2 || w.used == 0 {
		t.Fatalf("growth budget failure: %x, %v, %v; calls=%d", out, changed, err, calls)
	}
	w.close()
	if used := w.budget.Status().Used; used != 0 {
		t.Fatalf("workspace leaked %d bytes", used)
	}
	tooLarge := make([]byte, maxBody+1)
	out, changed, err = transformWire(data, func(wireField) ([]byte, bool, error) { return tooLarge, true, nil }, ytWorkspace(t, maxWork))
	if err == nil || changed || out != nil {
		t.Fatalf("accepted oversized replacement: %v, %v", changed, err)
	}
	out, changed, err = transformWire(tooLarge, func(wireField) ([]byte, bool, error) { t.Fatal("called for oversized input"); return nil, false, nil }, ytWorkspace(t, maxWork))
	if err == nil || changed || out != nil {
		t.Fatalf("accepted oversized input: %v, %v", changed, err)
	}
	out, changed, err = transformWire(data, func(wireField) ([]byte, bool, error) { return tooLarge[:maxBody], true, nil }, ytWorkspace(t, maxWork))
	if err == nil || changed || out != nil {
		t.Fatal("ignored byte field framing size")
	}
}

func TestTransformWireReplacementBudget(t *testing.T) {
	original := bytes.Repeat([]byte("a"), 512<<10)
	replacement := bytes.Repeat([]byte("b"), len(original))
	suffix := []byte{0xa0, 0x06, 0x81, 0x00}
	input := ytJoin(ytBytes(1, original), suffix)
	want := ytJoin(ytBytes(1, replacement), suffix)
	w := ytWorkspace(t, int64(len(want))+memoryOverhead)
	out, changed, err := transformWire(input, func(f wireField) ([]byte, bool, error) {
		if f.number != 1 {
			return nil, false, nil
		}
		return replacement, true, nil
	}, w)
	if err != nil || !changed || !bytes.Equal(out, want) {
		t.Fatalf("single-output budget: changed=%v err=%v used=%d", changed, err, w.used)
	}
	if !bytes.Equal(input, ytJoin(ytBytes(1, original), suffix)) || !bytes.Equal(replacement, bytes.Repeat([]byte("b"), len(original))) {
		t.Fatal("borrowed input or replacement was modified")
	}
	if w.budget.Status().Peak != int64(len(want))+memoryOverhead {
		t.Fatal("replacement allocated an intermediate field", w.budget.Status())
	}
	w.close()
	if w.budget.Status().Used != 0 {
		t.Fatal("replacement budget leaked", w.budget.Status())
	}
}

func TestBytesField(t *testing.T) {
	input := ytBytes(84813246, nil)
	replace := func(wireField) ([]byte, bool, error) { return []byte("test"), true, nil }
	w := ytWorkspace(t, maxWork)
	out, changed, err := transformWire(input, replace, w)
	if err != nil || !changed || !bytes.Equal(out, ytBytes(84813246, []byte("test"))) || w.used <= int64(len(out)) || w.used != w.budget.Status().Used {
		t.Fatalf("field = %x, %v; used=%d", out, err, w.used)
	}
	if _, _, err := transformWire([]byte{0}, replace, w); err == nil {
		t.Fatal("accepted invalid field number")
	}
	if _, _, err := transformWire(input, replace, ytWorkspace(t, 1)); err == nil {
		t.Fatal("ignored byte-field budget")
	}
	for _, payload := range [][]byte{nil, {}} {
		out, changed, err := transformWire(input, func(wireField) ([]byte, bool, error) { return payload, true, nil }, w)
		var want []byte
		if payload != nil {
			want = input
		}
		if err != nil || !changed || !bytes.Equal(out, want) {
			t.Fatalf("empty payload: out=%x want=%x changed=%v err=%v", out, want, changed, err)
		}
	}
}
