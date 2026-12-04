// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"mime"
	"strings"
)

var errAuthentication = errors.New("youtube control authentication failed")

func authenticate(key keyMaterial, content, iv, signature []byte) bool {
	if len(iv) != aes.BlockSize || len(signature) != sha256.Size || len(content) == 0 || len(content) > maxBody {
		return false
	}
	mac := hmac.New(sha256.New, key[16:])
	_, _ = mac.Write(content)
	_, _ = mac.Write(iv)
	return hmac.Equal(mac.Sum(nil), signature)
}

func crypt(key keyMaterial, input, iv []byte, w *workspace) ([]byte, error) {
	if len(iv) != aes.BlockSize {
		return nil, errUnknown
	}
	out, err := w.alloc(len(input))
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key[:16])
	if err != nil {
		return nil, err
	}
	cipher.NewCTR(block, iv).XORKeyStream(out, input)
	return out, nil
}

func seal(key keyMaterial, plain []byte, algorithm uint64, w *workspace) (content []byte, iv [16]byte, signature [32]byte, err error) {
	compressed, err := encodeContent(plain, algorithm, w)
	if err != nil {
		return
	}
	if _, err = rand.Read(iv[:]); err != nil {
		return
	}
	content, err = crypt(key, compressed, iv[:], w)
	if err != nil {
		return
	}
	mac := hmac.New(sha256.New, key[16:])
	_, _ = mac.Write(content)
	_, _ = mac.Write(iv[:])
	copy(signature[:], mac.Sum(nil))
	return
}

func rewriteOnesie(header, data []byte, key keyMaterial, w *workspace) ([]byte, []byte, bool, error) {
	kind, _, err := fieldUint(header, 1)
	if err != nil {
		return nil, nil, false, err
	}
	var ct, iv, sig []byte
	var algorithm uint64
	var params []byte
	var ok bool
	switch kind {
	case 25:
		ct, ok, err = fieldBytes(data, 1)
		if err != nil || !ok {
			return nil, nil, false, errUnknown
		}
		sig, ok, err = fieldBytes(data, 2)
		if err != nil || !ok {
			return nil, nil, false, errUnknown
		}
		iv, ok, err = fieldBytes(data, 3)
		if err != nil || !ok {
			return nil, nil, false, errUnknown
		}
		algorithm, _, err = fieldUint(data, 4)
	case 0:
		params, ok, err = fieldBytes(header, 4)
		if err != nil || !ok {
			return nil, nil, false, errUnknown
		}
		sig, ok, err = fieldBytes(params, 4)
		if err != nil || !ok {
			return nil, nil, false, errUnknown
		}
		iv, ok, err = fieldBytes(params, 5)
		if err != nil || !ok {
			return nil, nil, false, errUnknown
		}
		algorithm, _, err = fieldUint(params, 6)
		ct = data
	default:
		return nil, nil, false, errUnknown
	}
	if err != nil {
		return nil, nil, false, err
	}
	if !authenticate(key, ct, iv, sig) {
		return nil, nil, false, errAuthentication
	}
	plain, err := crypt(key, ct, iv, w)
	if err != nil {
		return nil, nil, false, err
	}
	plain, err = decodeAlgorithm(plain, algorithm, w)
	if err != nil {
		return nil, nil, false, err
	}
	var changed bool
	if kind == 25 {
		plain, changed, err = rewriteMessage(plain, kindOnesieWatch, false, w)
	} else {
		plain, changed, err = rewriteProxyResponse(plain, w)
	}
	if err != nil || !changed {
		return header, data, false, err
	}
	ct, newIV, newSig, err := seal(key, plain, algorithm, w)
	if err != nil {
		return nil, nil, false, err
	}
	if kind == 25 {
		out, _, err := transformWire(data, func(f wireField) ([]byte, bool, error) {
			var b []byte
			switch f.number {
			case 1:
				b = ct
			case 2:
				b = newSig[:]
			case 3:
				b = newIV[:]
			default:
				return nil, false, nil
			}
			return b, true, nil
		}, w)
		return header, out, err == nil, err
	}
	params, _, err = transformWire(params, func(f wireField) ([]byte, bool, error) {
		var b []byte
		switch f.number {
		case 4:
			b = newSig[:]
		case 5:
			b = newIV[:]
		default:
			return nil, false, nil
		}
		return b, true, nil
	}, w)
	if err != nil {
		return nil, nil, false, err
	}
	header, _, err = transformWire(header, func(f wireField) ([]byte, bool, error) {
		if f.number != 4 {
			return nil, false, nil
		}
		return params, true, nil
	}, w)
	return header, ct, err == nil, err
}

func innerHeader(data []byte) (name, value []byte, err error) {
	n, ok, err := fieldBytes(data, 1)
	if err != nil || !ok || len(n) > 128 {
		return nil, nil, errUnknown
	}
	v, ok, err := fieldBytes(data, 2)
	if err != nil || !ok || len(v) > 8192 {
		return nil, nil, errUnknown
	}
	return n, v, nil
}

func rewriteProxyResponse(data []byte, w *workspace) ([]byte, bool, error) {
	status, ok, err := fieldUint(data, 1)
	if err != nil || !ok || status != 1 {
		return data, false, errUnknown
	}
	httpStatus, ok, err := fieldUint(data, 2)
	if err != nil || !ok || httpStatus != 200 {
		return data, false, errUnknown
	}
	body, ok, err := fieldBytes(data, 4)
	if err != nil || !ok {
		return data, false, errUnknown
	}
	var contentType, encoding []byte
	var haveType, haveEncoding bool
	count := 0
	err = walkFields(data, func(f wireField) error {
		if f.number != 3 {
			return nil
		}
		count++
		if count > 128 {
			return errUnknown
		}
		name, value, e := innerHeader(f.data)
		if e != nil {
			return e
		}
		switch {
		case bytes.EqualFold(name, []byte("content-type")):
			if haveType {
				return errUnknown
			}
			haveType = true
			contentType = value
		case bytes.EqualFold(name, []byte("content-encoding")):
			if haveEncoding {
				return errUnknown
			}
			haveEncoding = true
			encoding = value
		case bytes.EqualFold(name, []byte("content-range")):
			return errUnknown
		}
		return nil
	})
	if err != nil {
		return data, false, err
	}
	if !haveType {
		return data, false, errUnknown
	}
	release, err := w.scratch(32*int64(len(contentType)+len(encoding)) + 64<<10)
	if err != nil {
		return data, false, err
	}
	defer release()
	jsonBody, valid := bodyType(string(contentType))
	if !valid {
		return data, false, errUnknown
	}
	body, err = decodeContent(body, string(encoding), w)
	if err != nil {
		return data, false, err
	}
	body, changed, err := rewriteMessage(body, kindPlayer, jsonBody, w)
	if err != nil || !changed {
		return data, false, err
	}
	return transformWire(data, func(f wireField) ([]byte, bool, error) {
		if f.number == 4 {
			return body, true, nil
		}
		if f.number == 3 {
			name, _, e := innerHeader(f.data)
			if e != nil {
				return nil, false, e
			}
			if staleHeader(string(name)) {
				return nil, true, nil
			}
		}
		return nil, false, nil
	}, w)
}

func bodyType(value string) (jsonBody, valid bool) {
	media, _, err := mime.ParseMediaType(value)
	if err != nil {
		return false, false
	}
	switch strings.ToLower(media) {
	case "application/json":
		return true, true
	case "application/x-protobuf", "application/vnd.google.protobuf", "application/protobuf":
		return false, true
	default:
		return false, false
	}
}

func staleHeader(name string) bool {
	switch strings.ToLower(name) {
	case "content-encoding", "content-length", "transfer-encoding", "trailer", "content-md5", "digest", "content-digest", "repr-digest", "etag", "last-modified", "accept-ranges":
		return true
	default:
		return false
	}
}
