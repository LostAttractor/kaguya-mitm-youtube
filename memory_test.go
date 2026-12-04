// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"bytes"
	"testing"

	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

func TestWorkspaceAccountsAllocationRecords(t *testing.T) {
	w := ytWorkspace(t, 4096)
	count := 0
	for {
		if _, err := w.alloc(1); err != nil {
			break
		}
		count++
	}
	want := int64(count) * (1 + memoryOverhead)
	if count == 0 || w.used != want || w.budget.Status().Used != want || count >= 4096 {
		t.Fatal(count, w.used, w.budget.Status())
	}
}

func TestWorkspaceAccountsCapacityAndGrowth(t *testing.T) {
	w := ytWorkspace(t, 2*maxWork)
	data, err := w.read(bytes.NewReader([]byte{1}), maxBody)
	if err != nil || len(data) != 1 || cap(data) <= len(data) || w.used != int64(cap(data))+memoryOverhead || w.used != w.budget.Status().Used {
		t.Fatal(len(data), cap(data), w.used, err, w.budget.Status())
	}
	w.close()
	if err := w.reserve(maxWork - 2048 - memoryOverhead); err != nil {
		t.Fatal(err)
	}
	if _, err := w.read(bytes.NewReader(make([]byte, 4096)), maxBody); err == nil {
		t.Fatal("read did not reserve headroom for peak growth")
	}
	if w.budget.Status().Peak > maxWork || w.used != w.budget.Status().Used {
		t.Fatal(w.used, w.budget.Status())
	}
}

func TestCodecCannotExceedTransactionLimit(t *testing.T) {
	for _, algorithm := range []uint64{1, 2} {
		w := ytWorkspace(t, 2*maxWork)
		if err := w.reserve(maxWork - 8<<20 - memoryOverhead); err != nil {
			t.Fatal(err)
		}
		if _, err := encodeContent([]byte("hello"), algorithm, w); err == nil {
			t.Fatal("transaction budget was not reserved for compressed output", algorithm)
		}
		if w.budget.Status().Peak > maxWork || w.used != w.budget.Status().Used {
			t.Fatal(w.used, w.budget.Status())
		}
	}
}

func TestProxyHeadersDoNotCopyUnknownValues(t *testing.T) {
	data := ytJoin(ytUint(1, 1), ytUint(2, 200), ytBytes(4, ytPlayer(ytPlacement())))
	for range 127 {
		data = append(data, ytBytes(3, ytJoin(ytBytes(1, []byte("Unrecognized")), ytBytes(2, bytes.Repeat([]byte{'a'}, 8192))))...)
	}
	data = append(data, ytBytes(3, ytJoin(ytBytes(1, []byte("Content-Type")), ytBytes(2, []byte("application/x-protobuf"))))...)
	w := &workspace{ctx: t.Context(), budget: membuffer.NewBudget(1)}
	allocations := testing.AllocsPerRun(20, func() {
		_, changed, err := rewriteProxyResponse(data, w)
		if err == nil || changed {
			t.Fatal("MIME parsing budget was bypassed")
		}
		w.close()
	})
	if allocations > 2 || w.budget.Status().Used != 0 {
		t.Fatal("unknown header values were copied", allocations, w.budget.Status())
	}
}
