// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"context"
	"io"
	"unsafe"

	"github.com/LostAttractor/kaguya/common/fileio"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

const (
	maxBody    = 8 << 20
	maxRequest = 64 << 10
	maxHeader  = 16 << 10
	maxWork    = 96 << 20
)

type workspace struct {
	ctx    context.Context
	budget *membuffer.Budget
	used   int64
	memory *heldMemory
}

type heldMemory struct {
	reservation membuffer.Reservation
	view        *membuffer.View
	next        *heldMemory
}

const memoryOverhead = int64(unsafe.Sizeof(heldMemory{}))

func (w *workspace) reserve(n int64) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	if n < 0 || n > maxWork-w.used-memoryOverhead {
		return membuffer.ErrTooLarge
	}
	n += memoryOverhead
	r, err := w.budget.Reserve(n)
	if err != nil {
		return err
	}
	w.used += n
	w.memory = &heldMemory{reservation: r, next: w.memory}
	return nil
}

func (w *workspace) alloc(n int) ([]byte, error) {
	if err := w.reserve(int64(n)); err != nil {
		return nil, err
	}
	return make([]byte, n), nil
}

func (w *workspace) read(r io.Reader, limit int64) ([]byte, error) {
	if err := w.reserve(0); err != nil {
		return nil, err
	}
	slot := w.memory
	limit = min(limit, (maxWork-w.used)/2-1)
	if limit <= 0 {
		return nil, membuffer.ErrTooLarge
	}
	v, err := membuffer.Read(fileio.NewContextReader(w.ctx, r), limit, w.budget)
	if v != nil {
		slot.view = v
		w.used += int64(cap(v.Bytes()))
		return v.Bytes(), err
	}
	return nil, err
}

func (w *workspace) close() {
	for node := w.memory; node != nil; node = node.next {
		node.view.Close()
		node.reservation.Close()
	}
	w.memory, w.used = nil, 0
}
