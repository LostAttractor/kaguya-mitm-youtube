// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"errors"

	"google.golang.org/protobuf/encoding/protowire"
)

var (
	errWire        = errors.New("invalid protobuf wire message")
	errWireField   = errors.New("duplicate or wrongly typed protobuf field")
	errMessageSize = errors.New("rewritten message exceeds body limit")
)

type wireField struct {
	number protowire.Number
	typ    protowire.Type
	raw    []byte
	data   []byte
	value  uint64
}

func walkFields(data []byte, visit func(wireField) error) error {
	for len(data) != 0 {
		number, typ, tagLen := protowire.ConsumeTag(data)
		if tagLen < 0 || !number.IsValid() {
			return errWire
		}
		f := wireField{number: number, typ: typ}
		payload := data[tagLen:]
		var n int
		switch typ {
		case protowire.VarintType:
			f.value, n = protowire.ConsumeVarint(payload)
		case protowire.Fixed32Type:
			var value uint32
			value, n = protowire.ConsumeFixed32(payload)
			f.value = uint64(value)
		case protowire.Fixed64Type:
			f.value, n = protowire.ConsumeFixed64(payload)
		case protowire.BytesType:
			f.data, n = protowire.ConsumeBytes(payload)
		default:
			return errWire
		}
		if n < 0 {
			return errWire
		}
		f.raw, data = data[:tagLen+n], data[tagLen+n:]
		if visit != nil {
			if err := visit(f); err != nil {
				return err
			}
		}
	}
	return nil
}

func fieldBytes(data []byte, n protowire.Number) ([]byte, bool, error) {
	var value []byte
	var found bool
	err := walkFields(data, func(f wireField) error {
		if f.number != n {
			return nil
		}
		if found || f.typ != protowire.BytesType {
			return errWireField
		}
		value, found = f.data, true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return value, found, nil
}

func fieldUint(data []byte, n protowire.Number) (uint64, bool, error) {
	var value uint64
	var found bool
	err := walkFields(data, func(f wireField) error {
		if f.number != n {
			return nil
		}
		if found || f.typ != protowire.VarintType {
			return errWireField
		}
		value, found = f.value, true
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return value, found, nil
}

// Replacements are borrowed length-delimited payloads; nil deletes a field.
func transformWire(data []byte, fn func(wireField) ([]byte, bool, error), w *workspace) ([]byte, bool, error) {
	if len(data) > maxBody {
		return nil, false, errMessageSize
	}
	if err := w.ctx.Err(); err != nil {
		return nil, false, err
	}
	if err := walkFields(data, nil); err != nil {
		return nil, false, err
	}
	var out []byte
	changed, offset := false, 0
	err := walkFields(data, func(f wireField) error {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		replacement, replace, err := fn(f)
		if err != nil {
			return err
		}
		size := len(f.raw)
		if replace {
			size = 0
			if replacement != nil {
				if len(replacement) > maxBody {
					return errMessageSize
				}
				size = protowire.SizeTag(f.number) + protowire.SizeBytes(len(replacement))
			}
		}
		if !changed && !replace {
			offset += len(f.raw)
			return nil
		}
		if !changed {
			if size > maxBody-offset {
				return errMessageSize
			}
			out, err = w.alloc(max(len(data), offset+size))
			if err != nil {
				return err
			}
			copy(out, data[:offset])
			out, changed = out[:offset], true
		}
		if size > maxBody-len(out) {
			return errMessageSize
		}
		if needed := len(out) + size; needed > cap(out) {
			grown, err := w.alloc(max(needed, min(maxBody, 2*cap(out))))
			if err != nil {
				return err
			}
			copy(grown, out)
			out = grown[:len(out)]
		}
		if !replace {
			out = append(out, f.raw...)
		} else if replacement != nil {
			out = protowire.AppendTag(out, f.number, protowire.BytesType)
			out = protowire.AppendBytes(out, replacement)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if !changed {
		return data, false, nil
	}
	return out, true, nil
}
