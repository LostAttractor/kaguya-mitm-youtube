// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"github.com/sirupsen/logrus"
)

func umpIntSize(first byte) int {
	switch {
	case first < 128:
		return 1
	case first < 192:
		return 2
	case first < 224:
		return 3
	case first < 240:
		return 4
	default:
		return 5
	}
}

func appendUMPInt(b []byte, v uint32) []byte {
	switch {
	case v < 0x80:
		return append(b, byte(v))
	case v < 0x4000:
		return append(b, 0x80|byte(v&0x3f), byte(v>>6))
	case v < 0x200000:
		return append(b, 0xc0|byte(v&0x1f), byte(v>>5), byte(v>>13))
	case v < 0x10000000:
		return append(b, 0xe0|byte(v&0xf), byte(v>>4), byte(v>>12), byte(v>>20))
	default:
		return append(b, 0xf0, byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
	}
}

func decodeUMPInt(b []byte) uint32 {
	switch len(b) {
	case 1:
		return uint32(b[0])
	case 2:
		return uint32(b[0]&0x3f) | uint32(b[1])<<6
	case 3:
		return uint32(b[0]&0x1f) | uint32(b[1])<<5 | uint32(b[2])<<13
	case 4:
		return uint32(b[0]&0xf) | uint32(b[1])<<4 | uint32(b[2])<<12 | uint32(b[3])<<20
	default:
		return uint32(b[1]) | uint32(b[2])<<8 | uint32(b[3])<<16 | uint32(b[4])<<24
	}
}

type stickyReader struct {
	source  io.Reader
	pending error
}

func (r *stickyReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.pending != nil {
		return 0, r.pending
	}
	n, err := r.source.Read(p)
	if n > 0 && err != nil {
		r.pending = err
		return n, nil
	}
	return n, err
}

func readUMPHeader(r io.Reader, raw *[10]byte) (n int, typ, size uint32, err error) {
	for i := range 2 {
		start := n
		var count int
		count, err = io.ReadFull(r, raw[n:n+1])
		n += count
		if err != nil {
			if n > 0 && errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return
		}
		length := umpIntSize(raw[start])
		count, err = io.ReadFull(r, raw[n:start+length])
		n += count
		if err != nil {
			return
		}
		v := decodeUMPInt(raw[start:n])
		if i == 0 {
			typ = v
		} else {
			size = v
		}
	}
	return
}

type umpBody struct {
	ctx         context.Context
	reader      stickyReader
	closeSource func() error
	budget      *membuffer.Budget
	key         keyMaterial
	readMu      sync.Mutex
	closed      atomic.Bool
	headers     [2][10]byte
	queue       [4][]byte
	index       int
	work        *workspace
	remaining   uint32
	passthrough bool
	terminal    error
	done        bool
	observation *protocolObservation
	logger      *logrus.Entry
	stats       *diagnostics
	trace       *plugin.TraceRecorder
	media       bool
	firstMedia  bool
}

func newUMPBody(ctx context.Context, source io.ReadCloser, budget *membuffer.Budget, key keyMaterial) *umpBody {
	return &umpBody{ctx: ctx, reader: stickyReader{source: source}, closeSource: sync.OnceValue(source.Close), budget: budget, key: key}
}

func (b *umpBody) discard() {
	if b.work != nil {
		b.work.close()
		b.work = nil
	}
	b.queue = [4][]byte{}
	b.index = 0
}

func (b *umpBody) Close() error {
	b.closed.Store(true)
	err := b.closeSource()
	b.readMu.Lock()
	defer b.readMu.Unlock()
	b.discard()
	b.done = true
	return err
}

func (b *umpBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	b.readMu.Lock()
	defer b.readMu.Unlock()
	for {
		if err := b.ctx.Err(); err != nil {
			b.discard()
			b.done = true
			_ = b.closeSource()
			return 0, err
		}
		if b.closed.Load() || b.done {
			return 0, io.EOF
		}
		for b.index < len(b.queue) && len(b.queue[b.index]) == 0 {
			b.index++
		}
		if b.index < len(b.queue) {
			n := copy(p, b.queue[b.index])
			b.queue[b.index] = b.queue[b.index][n:]
			return n, nil
		}
		b.discard()
		if b.terminal != nil {
			b.done = true
			_ = b.closeSource()
			return 0, b.terminal
		}
		if b.passthrough || b.remaining > 0 {
			dst := p
			if !b.passthrough {
				dst = p[:min(int64(len(p)), int64(b.remaining))]
			}
			n, err := b.reader.Read(dst)
			if n > 0 && b.media && !b.passthrough && !b.firstMedia {
				b.firstMedia = true
				b.observation.eventWith(b.logger, "ump_first_media_payload")
				b.trace.Event("ump_first_media_payload")
			}
			if !b.passthrough {
				b.remaining -= uint32(n)
			}
			if err != nil {
				if errors.Is(err, io.EOF) && !b.passthrough && b.remaining != 0 {
					err = io.ErrUnexpectedEOF
				}
				b.terminal = err
				if n == 0 {
					continue
				}
			}
			return n, nil
		}
		b.next()
	}
}

func (b *umpBody) next() {
	n, typ, size, err := readUMPHeader(&b.reader, &b.headers[0])
	b.queue[0] = b.headers[0][:n]
	if err != nil {
		b.terminal = err
		return
	}
	b.media = typ == 21
	if typ != 10 {
		b.remaining = size
		return
	}
	result := unrecognized
	defer func() {
		if result == readFailure && (b.closed.Load() || b.ctx.Err() != nil) {
			result = canceled
		}
		b.stats.record(opUMP, result)
		switch result {
		case rewritten:
			b.trace.Event("ump_rewritten")
		case notModified:
			b.trace.Event("ump_not_modified")
		default:
			b.trace.Event("ump_control", plugin.TraceAttr{Key: "outcome", Value: outcomeNames[result]})
		}
	}()
	if size > maxHeader {
		result = sizeLimit
		b.remaining = size
		return
	}
	started := time.Now()
	buffered := false
	defer func() {
		if !buffered {
			b.observation.stageWith(b.logger, "ump_control_buffer", started)
		}
	}()
	w := &workspace{ctx: b.ctx, budget: b.budget}
	b.work = w
	header, err := w.alloc(int(size))
	if err != nil {
		result = errorOutcome(err, processingFailure)
		b.passthrough = true
		return
	}
	read, err := io.ReadFull(&b.reader, header)
	b.queue[1] = header[:read]
	if err != nil {
		result = errorOutcome(err, readFailure)
		b.terminal = truncated(err)
		return
	}
	kind, _, err := fieldUint(header, 1)
	if err != nil {
		result = errorOutcome(err, invalidData)
		return
	}
	if kind != 0 && kind != 25 {
		result = unsupportedProfile
		return
	}
	if kind == 0 {
		if _, ok, e := fieldBytes(header, 4); e != nil || !ok {
			if e != nil {
				result = errorOutcome(e, invalidData)
			}
			return
		}
	}
	n, typ, size, err = readUMPHeader(&b.reader, &b.headers[1])
	b.queue[2] = b.headers[1][:n]
	if err != nil {
		result = errorOutcome(err, readFailure)
		b.terminal = err
		return
	}
	if typ != 11 || size > maxBody {
		if size > maxBody {
			result = sizeLimit
		}
		b.media = typ == 21
		b.remaining = size
		return
	}
	data, err := w.alloc(int(size))
	if err != nil {
		result = errorOutcome(err, processingFailure)
		b.passthrough = true
		return
	}
	read, err = io.ReadFull(&b.reader, data)
	b.queue[3] = data[:read]
	if err != nil {
		result = errorOutcome(err, readFailure)
		b.terminal = truncated(err)
		return
	}
	b.observation.stageWith(b.logger, "ump_control_buffer", started)
	buffered = true
	b.observation.eventWith(b.logger, "ump_control_complete")
	defer b.observation.stageWith(b.logger, "ump_control_transform", time.Now())
	newHeader, newData, changed, err := rewriteOnesie(header, data, b.key, w)
	if err != nil {
		result = errorOutcome(err, invalidData)
		return
	}
	if !changed {
		result = notModified
		return
	}
	h := appendUMPInt(b.headers[0][:0], 10)
	h = appendUMPInt(h, uint32(len(newHeader)))
	d := appendUMPInt(b.headers[1][:0], 11)
	d = appendUMPInt(d, uint32(len(newData)))
	b.queue = [4][]byte{h, newHeader, d, newData}
	result = rewritten
}

func truncated(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}
