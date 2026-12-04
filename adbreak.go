// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

func rewriteAdBreakJSON(data []byte, w *workspace) ([]byte, bool, error) {
	scan, err := scanJSONDocument(data, jsonAdBreak, w)
	if err != nil {
		return nil, false, err
	}
	value := scan.adThrottled
	if value.end == 0 {
		return data, false, nil
	}
	out, err := w.alloc(len(data) - (value.end - value.start) + len("true"))
	if err != nil {
		return nil, false, err
	}
	n := copy(out, data[:value.start])
	n += copy(out[n:], "true")
	copy(out[n:], data[value.end:])
	return out, true, nil
}
