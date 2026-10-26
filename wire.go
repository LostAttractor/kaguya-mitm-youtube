// SPDX-License-Identifier: AGPL-3.0-only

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

func (w *workspace) bytesField(n protowire.Number, data []byte) ([]byte, error) {
	if !n.IsValid() {
		return nil, errWire
	}
	if len(data) > maxBody {
		return nil, errMessageSize
	}
	size := protowire.SizeTag(n) + protowire.SizeBytes(len(data))
	if size > maxBody {
		return nil, errMessageSize
	}
	out, err := w.alloc(size)
	if err != nil {
		return nil, err
	}
	out = protowire.AppendTag(out[:0], n, protowire.BytesType)
	return protowire.AppendBytes(out, data), nil
}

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
		if !replace {
			replacement = f.raw
		}
		if !changed && !replace {
			offset += len(f.raw)
			return nil
		}
		if !changed {
			if len(replacement) > maxBody-offset {
				return errMessageSize
			}
			out, err = w.alloc(max(len(data), offset+len(replacement)))
			if err != nil {
				return err
			}
			copy(out, data[:offset])
			out, changed = out[:offset], true
		}
		if len(replacement) > maxBody-len(out) {
			return errMessageSize
		}
		if needed := len(out) + len(replacement); needed > cap(out) {
			grown, err := w.alloc(max(needed, min(maxBody, 2*cap(out))))
			if err != nil {
				return err
			}
			copy(grown, out)
			out = grown[:len(out)]
		}
		out = append(out, replacement...)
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
