// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"io"
	"strings"

	"github.com/LostAttractor/kaguya/common/fileio"
	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"github.com/andybalholm/brotli"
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

func decodeContent(data []byte, encoding string, w *workspace) ([]byte, error) {
	encoding, supported := contentEncoding(encoding)
	if !supported {
		return nil, errUnsupportedEncoding
	}
	if encoding == "identity" {
		return data, nil
	}
	var reserve int64 = 1 << 20
	if encoding == "br" {
		var err error
		reserve, err = brotliWorkspace(data)
		if err != nil {
			return nil, err
		}
	}
	release, err := w.scratch(reserve)
	if err != nil {
		return nil, err
	}
	defer release()
	source := fileio.NewContextReader(w.ctx, bytes.NewReader(data))
	var reader io.Reader
	var closer io.Closer
	switch encoding {
	case "gzip":
		r, e := gzip.NewReader(source)
		if e != nil {
			return nil, e
		}
		reader, closer = r, r
	case "deflate":
		r, e := zlib.NewReader(source)
		if e != nil {
			r = flate.NewReader(fileio.NewContextReader(w.ctx, bytes.NewReader(data)))
		}
		reader, closer = r, r
	case "br":
		reader = brotli.NewReader(source)
	}
	if closer != nil {
		defer closer.Close()
	}
	return w.read(reader, maxBody)
}

func encodeContent(data []byte, algorithm uint64, w *workspace) ([]byte, error) {
	if algorithm == 0 {
		return data, nil
	}
	if algorithm != 1 && algorithm != 2 {
		return nil, errUnsupportedEncoding
	}
	release, err := w.scratch(8 << 20)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := w.reserve(0); err != nil {
		return nil, err
	}
	slot := w.memory
	limit := min(int64(maxBody), (maxWork-w.used)/2)
	if limit <= 0 {
		return nil, membuffer.ErrTooLarge
	}
	out := membuffer.Buffer{Budget: w.budget, Limit: limit}
	defer out.Close()
	var writer io.WriteCloser
	if algorithm == 1 {
		writer, err = gzip.NewWriterLevel(&out, gzip.BestSpeed)
	} else {
		writer = brotli.NewWriterOptions(&out, brotli.WriterOptions{Quality: 1, LGWin: 16})
	}
	if err != nil {
		return nil, err
	}
	_, err = io.Copy(writer, fileio.NewContextReader(w.ctx, bytes.NewReader(data)))
	closeErr := writer.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	view := out.View()
	slot.view = view
	w.used += int64(cap(view.Bytes()))
	return view.Bytes(), nil
}

func decodeAlgorithm(data []byte, algorithm uint64, w *workspace) ([]byte, error) {
	switch algorithm {
	case 0:
		return data, nil
	case 1:
		return decodeContent(data, "gzip", w)
	case 2:
		return decodeContent(data, "br", w)
	default:
		return nil, errUnsupportedEncoding
	}
}
