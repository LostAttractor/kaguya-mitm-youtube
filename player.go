// SPDX-License-Identifier: AGPL-3.0-only

package youtube

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"slices"

	"google.golang.org/protobuf/encoding/protowire"
)

type messageKind uint8

const (
	kindPlayer messageKind = iota
	kindWatch
	kindOnesieWatch
)

var errJSONShape = errors.New("ambiguous or excessively nested JSON")

func rewriteMessage(data []byte, kind messageKind, jsonBody bool, w *workspace) ([]byte, bool, error) {
	if len(data) > maxBody {
		return nil, false, errMessageSize
	}
	if err := w.ctx.Err(); err != nil {
		return nil, false, err
	}
	if kind > kindOnesieWatch {
		return nil, false, errWireField
	}
	if jsonBody {
		return rewritePlayerJSON(data, kind, w)
	}
	if kind == kindPlayer {
		return rewritePlayer(data, w)
	}
	contents := protowire.Number(1)
	if kind == kindOnesieWatch {
		contents = 4
	}
	return transformWire(data, func(f wireField) ([]byte, bool, error) {
		if f.number != contents {
			return nil, false, nil
		}
		if f.typ != protowire.BytesType {
			return nil, false, errWireField
		}
		if _, _, err := fieldBytes(f.data, 2); err != nil {
			return nil, false, err
		}
		out, changed, err := transformWire(f.data, func(player wireField) ([]byte, bool, error) {
			if player.number != 2 {
				return nil, false, nil
			}
			out, changed, err := rewritePlayer(player.data, w)
			if err != nil || !changed {
				return nil, false, err
			}
			raw, err := w.bytesField(player.number, out)
			return raw, true, err
		}, w)
		if err != nil || !changed {
			return nil, false, err
		}
		raw, err := w.bytesField(f.number, out)
		return raw, true, err
	}, w)
}

func validVideoID(id []byte) bool {
	if len(id) != 11 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func playerWireGuard(data []byte) (bool, error) {
	status, _, err := fieldBytes(data, 2)
	if err != nil {
		return false, err
	}
	if err := walkFields(status, nil); err != nil {
		return false, err
	}
	details, _, err := fieldBytes(data, 11)
	if err != nil {
		return false, err
	}
	id, _, err := fieldBytes(details, 1)
	if err != nil {
		return false, err
	}
	streaming, _, err := fieldBytes(data, 4)
	if err != nil {
		return false, err
	}
	var formats bool
	err = walkFields(streaming, func(f wireField) error {
		if f.number != 2 && f.number != 3 {
			return nil
		}
		if f.typ != protowire.BytesType {
			return errWireField
		}
		if err := walkFields(f.data, nil); err != nil {
			return err
		}
		formats = formats || len(f.data) != 0
		return nil
	})
	return validVideoID(id) && formats, err
}

func rewritePlayer(data []byte, w *workspace) ([]byte, bool, error) {
	guard, err := playerWireGuard(data)
	if err != nil {
		return nil, false, err
	}
	if !guard {
		return data, false, nil
	}
	tracking, _, err := fieldBytes(data, 9)
	if err != nil {
		return nil, false, err
	}
	conversion, _, err := fieldBytes(tracking, 18)
	if err != nil {
		return nil, false, err
	}
	if err := walkFields(conversion, nil); err != nil {
		return nil, false, err
	}
	return transformWire(data, func(f wireField) ([]byte, bool, error) {
		switch f.number {
		case 7, 68:
			if f.typ != protowire.BytesType {
				return nil, false, errWireField
			}
			renderer := protowire.Number(84813246)
			if f.number == 68 {
				renderer = 424701016
			}
			payload, found, err := fieldBytes(f.data, renderer)
			if err != nil {
				return nil, false, err
			}
			if err := walkFields(payload, nil); err != nil {
				return nil, false, err
			}
			return nil, found, nil
		case 9:
			out, changed, err := transformWire(f.data, func(t wireField) ([]byte, bool, error) {
				return nil, t.number == 18, nil
			}, w)
			if err != nil || !changed {
				return nil, false, err
			}
			raw, err := w.bytesField(f.number, out)
			return raw, true, err
		default:
			return nil, false, nil
		}
	}, w)
}

type jsonRole uint8

const (
	jsonUnknown jsonRole = iota
	jsonPlayer
	jsonStatus
	jsonDetails
	jsonStreaming
	jsonFormats
	jsonFormat
	jsonTracking
	jsonAdBreak
)

type jsonCut struct{ start, end int }

type jsonScan struct {
	statusSeen, statusOK, videoOK, formatsOK bool
	cuts                                     [3]jsonCut
	cutCount                                 int
	adThrottled                              jsonCut
}

func childJSONRole(role jsonRole, name string) jsonRole {
	switch role {
	case jsonPlayer:
		switch name {
		case "playabilityStatus":
			return jsonStatus
		case "videoDetails":
			return jsonDetails
		case "streamingData":
			return jsonStreaming
		case "playbackTracking":
			return jsonTracking
		}
	case jsonStreaming:
		if name == "formats" || name == "adaptiveFormats" {
			return jsonFormats
		}
	}
	return jsonUnknown
}

func jsonSpace(data []byte, offset int) int {
	for offset < len(data) {
		switch data[offset] {
		case ' ', '\t', '\n', '\r':
			offset++
		default:
			return offset
		}
	}
	return offset
}

func (s *jsonScan) member(role jsonRole, name string, raw []byte) bool {
	switch role {
	case jsonPlayer:
		return (name == "adPlacements" || name == "adSlots") && raw[0] == '[' && len(bytes.TrimSpace(raw[1:len(raw)-1])) != 0
	case jsonTracking:
		return name == "pageadViewthroughconversion" && raw[0] == '{'
	case jsonStatus:
		if name == "status" {
			s.statusSeen = true
			var status string
			s.statusOK = len(raw) <= 32 && json.Unmarshal(raw, &status) == nil && status == "OK"
		}
	case jsonDetails:
		if name == "videoId" && len(raw) <= 80 {
			var id string
			s.videoOK = json.Unmarshal(raw, &id) == nil && validVideoID([]byte(id))
		}
	case jsonFormat:
		if name == "itag" && len(raw) <= 20 {
			var itag uint64
			s.formatsOK = s.formatsOK || json.Unmarshal(raw, &itag) == nil && itag != 0
		}
	}
	return false
}

func (s *jsonScan) addCut(cut jsonCut) error {
	if s.cutCount == len(s.cuts) {
		return errJSONShape
	}
	s.cuts[s.cutCount], s.cutCount = cut, s.cutCount+1
	return nil
}

func scanJSON(d *jsontext.Decoder, data []byte, role jsonRole, depth int, s *jsonScan, w *workspace) error {
	if depth > 64 {
		return errJSONShape
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	kind := d.PeekKind()
	switch role {
	case jsonStatus, jsonDetails, jsonStreaming, jsonTracking, jsonFormat, jsonAdBreak:
		if kind != '{' {
			return errJSONShape
		}
	case jsonFormats:
		if kind != '[' {
			return errJSONShape
		}
	}
	switch kind {
	case '{':
		if _, err := d.ReadToken(); err != nil {
			return err
		}
		var pending jsonCut
		pendingSet, kept := false, false
		for d.PeekKind() != '}' {
			before := jsonSpace(data, int(d.InputOffset()))
			nameStart := before
			if nameStart < len(data) && data[nameStart] == ',' {
				nameStart = jsonSpace(data, nameStart+1)
			}
			token, err := d.ReadToken()
			if err != nil {
				return err
			}
			name := token.String()
			valueStart := jsonSpace(data, int(d.InputOffset()))
			if valueStart >= len(data) || data[valueStart] != ':' {
				return errJSONShape
			}
			valueStart = jsonSpace(data, valueStart+1)
			if err := scanJSON(d, data, childJSONRole(role, name), depth+1, s, w); err != nil {
				return err
			}
			valueEnd := int(d.InputOffset())
			if role == jsonAdBreak && name == "adThrottled" && bytes.Equal(data[valueStart:valueEnd], []byte("false")) {
				s.adThrottled = jsonCut{valueStart, valueEnd}
			}
			if s.member(role, name, data[valueStart:valueEnd]) {
				if !pendingSet {
					pending = jsonCut{nameStart, valueEnd}
					if kept {
						pending.start = before
					}
					pendingSet = true
				}
				pending.end = valueEnd
			} else {
				if pendingSet {
					if !kept {
						pending.end = before + 1
					}
					if err := s.addCut(pending); err != nil {
						return err
					}
					pendingSet = false
				}
				kept = true
			}
		}
		if pendingSet {
			if err := s.addCut(pending); err != nil {
				return err
			}
		}
		_, err := d.ReadToken()
		return err
	case '[':
		if _, err := d.ReadToken(); err != nil {
			return err
		}
		child := jsonUnknown
		if role == jsonFormats {
			child = jsonFormat
		}
		for d.PeekKind() != ']' {
			if err := scanJSON(d, data, child, depth+1, s, w); err != nil {
				return err
			}
		}
		_, err := d.ReadToken()
		return err
	default:
		_, err := d.ReadToken()
		return err
	}
}

func scanJSONDocument(data []byte, role jsonRole, w *workspace) (jsonScan, error) {
	var scan jsonScan
	if len(data) > maxBody {
		return scan, errMessageSize
	}
	if err := w.reserve(int64(len(data))*16 + 64<<10); err != nil {
		return scan, err
	}
	d := jsontext.NewDecoder(bytes.NewReader(data))
	if err := scanJSON(d, data, role, 0, &scan, w); err != nil {
		return scan, err
	}
	if _, err := d.ReadToken(); err != io.EOF {
		if err == nil {
			err = errJSONShape
		}
		return scan, err
	}
	return scan, nil
}

func rewritePlayerJSON(data []byte, kind messageKind, w *workspace) ([]byte, bool, error) {
	role := jsonUnknown
	if kind == kindPlayer {
		role = jsonPlayer
	}
	scan, err := scanJSONDocument(data, role, w)
	if err != nil {
		return nil, false, err
	}
	if !scan.videoOK || !scan.formatsOK || scan.statusSeen && !scan.statusOK || scan.cutCount == 0 {
		return data, false, nil
	}
	cuts := scan.cuts[:scan.cutCount]
	slices.SortFunc(cuts, func(a, b jsonCut) int { return a.start - b.start })
	out, err := w.alloc(len(data))
	if err != nil {
		return nil, false, err
	}
	out = out[:0]
	offset := 0
	for _, cut := range cuts {
		if cut.start > offset {
			out = append(out, data[offset:cut.start]...)
		}
		offset = max(offset, cut.end)
	}
	out = append(out, data[offset:]...)
	return out, true, nil
}
