// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"errors"
	"io"
	"strings"

	"github.com/LostAttractor/kaguya/component/plugin/codec"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
)

var errUnsupportedEncoding = errors.New("unsupported youtube encoding")

func (w *workspace) scratch(n int64) (func(), error) {
	if err := w.ctx.Err(); err != nil {
		return nil, err
	}
	if n < 0 || n > maxWork-w.used {
		return nil, membuffer.ErrTooLarge
	}
	r, err := w.budget.Reserve(n)
	if err != nil {
		return nil, err
	}
	w.used += n
	return func() { r.Close(); w.used -= n }, nil
}

func brotliWorkspace(data []byte) (int64, error) {
	if len(data) == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	bits := uint(16)
	if data[0]&1 != 0 {
		n := uint(data[0] >> 1 & 7)
		if n != 0 {
			bits = 17 + n
		} else {
			n = uint(data[0] >> 4 & 7)
			if n == 1 {
				return 0, errUnsupportedEncoding
			}
			bits = 17
			if n != 0 {
				bits = 8 + n
			}
		}
	}
	return 2*(int64(1)<<bits) + (2 << 20), nil
}

func contentEncoding(values ...string) (string, bool) {
	if len(values) == 0 {
		return "identity", true
	}
	if len(values) != 1 {
		return "", false
	}
	encoding := strings.ToLower(strings.TrimSpace(values[0]))
	switch encoding {
	case "", "identity":
		return "identity", true
	case "gzip", "deflate", "br":
		return encoding, true
	default:
		return encoding, false
	}
}

func runCodec(w *workspace, reserve int64, limits codec.Limits, run func(*codec.Codec) (*membuffer.View, error)) ([]byte, error) {
	if err := w.ctx.Err(); err != nil {
		return nil, err
	}
	if reserve > maxWork-w.used {
		return nil, membuffer.ErrTooLarge
	}
	if err := w.reserve(0); err != nil {
		return nil, err
	}
	slot := w.memory
	if limits.Wire <= 0 || limits.Decoded <= 0 {
		return nil, membuffer.ErrTooLarge
	}
	c, err := codec.New(w.ctx, w.budget, limits)
	if err != nil {
		return nil, err
	}
	view, err := run(c)
	if err != nil {
		if errors.Is(err, codec.ErrUnsupported) {
			return nil, errUnsupportedEncoding
		}
		return nil, err
	}
	slot.view = view
	w.used += int64(cap(view.Bytes()))
	return view.Bytes(), nil
}

func decodeContent(data []byte, encoding string, w *workspace) ([]byte, error) {
	encoding, supported := contentEncoding(encoding)
	if !supported {
		return nil, errUnsupportedEncoding
	}
	if encoding == "identity" {
		return data, nil
	}
	reserve := int64(1 << 20)
	if encoding == "br" {
		var err error
		if reserve, err = brotliWorkspace(data); err != nil {
			return nil, err
		}
	}
	limit := min(int64(maxBody), (maxWork-w.used-reserve)/2-1)
	return runCodec(w, reserve, codec.Limits{Wire: maxBody, Decoded: limit}, func(c *codec.Codec) (*membuffer.View, error) {
		return c.DecodeHTTPBytes(data, encoding)
	})
}

func encodeContent(data []byte, algorithm uint64, w *workspace) ([]byte, error) {
	encoding, err := algorithmEncoding(algorithm)
	if err != nil || encoding == "" {
		return data, err
	}
	const encodeWorkspace = 8 << 20
	limit := min(int64(maxBody), (maxWork-w.used-encodeWorkspace)/2)
	return runCodec(w, encodeWorkspace, codec.Limits{Wire: limit, Decoded: maxBody}, func(c *codec.Codec) (*membuffer.View, error) {
		return c.EncodeHTTPBytes(data, encoding)
	})
}

func decodeAlgorithm(data []byte, algorithm uint64, w *workspace) ([]byte, error) {
	encoding, err := algorithmEncoding(algorithm)
	if err != nil || encoding == "" {
		return data, err
	}
	return decodeContent(data, encoding, w)
}

func algorithmEncoding(algorithm uint64) (string, error) {
	switch algorithm {
	case 0:
		return "", nil
	case 1:
		return "gzip", nil
	case 2:
		return "br", nil
	default:
		return "", errUnsupportedEncoding
	}
}
