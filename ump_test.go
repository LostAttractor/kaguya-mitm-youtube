// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"testing"

	"github.com/LostAttractor/kaguya/pkg/membuffer"
	"github.com/andybalholm/brotli"
)

var testKey = keyMaterial{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32}

func testCompress(t testing.TB, data []byte, algorithm uint64) []byte {
	t.Helper()
	if algorithm == 0 {
		return bytes.Clone(data)
	}
	var b bytes.Buffer
	var writer io.WriteCloser
	if algorithm == 1 {
		writer = gzip.NewWriter(&b)
	} else {
		writer = brotli.NewWriterLevel(&b, 1)
	}
	if _, err := writer.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func testEncrypt(t testing.TB, data []byte) (ct, iv, sig []byte) {
	t.Helper()
	iv = bytes.Repeat([]byte{0x42}, 16)
	ct = make([]byte, len(data))
	block, err := aes.NewCipher(testKey[:16])
	if err != nil {
		t.Fatal(err)
	}
	cipher.NewCTR(block, iv).XORKeyStream(ct, data)
	mac := hmac.New(sha256.New, testKey[16:])
	mac.Write(ct)
	mac.Write(iv)
	return ct, iv, mac.Sum(nil)
}

func testDecrypt(t testing.TB, ct, iv, sig []byte, algorithm uint64) []byte {
	t.Helper()
	mac := hmac.New(sha256.New, testKey[16:])
	mac.Write(ct)
	mac.Write(iv)
	if !hmac.Equal(mac.Sum(nil), sig) {
		t.Fatal("output authentication failed")
	}
	plain := make([]byte, len(ct))
	block, _ := aes.NewCipher(testKey[:16])
	cipher.NewCTR(block, iv).XORKeyStream(plain, ct)
	if algorithm == 0 {
		return plain
	}
	var r io.Reader
	if algorithm == 1 {
		z, err := gzip.NewReader(bytes.NewReader(plain))
		if err != nil {
			t.Fatal(err)
		}
		defer z.Close()
		r = z
	} else {
		r = brotli.NewReader(bytes.NewReader(plain))
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func testOnesie(t testing.TB, kind, algorithm uint64, ads bool) (header, data, expected []byte) {
	t.Helper()
	keep := ytBytes(99, []byte("unknown"))
	clean := ytPlayer(keep)
	player := clean
	if ads {
		player = ytPlayer(keep, ytPlacement(), ytSlot())
	}
	var plain []byte
	if kind == 25 {
		plain = ytBytes(4, ytBytes(2, player))
		expected = ytBytes(4, ytBytes(2, clean))
	} else {
		meta := ytBytes(3, ytJoin(ytBytes(1, []byte("content-type")), ytBytes(2, []byte("application/x-protobuf"))))
		base := ytJoin(ytUint(1, 1), ytUint(2, 200), meta)
		plain = ytJoin(base, ytBytes(4, player))
		expected = ytJoin(base, ytBytes(4, clean))
	}
	ct, iv, sig := testEncrypt(t, testCompress(t, plain, algorithm))
	if kind == 25 {
		return ytUint(1, 25), ytJoin(ytBytes(1, ct), ytBytes(2, sig), ytBytes(3, iv), ytUint(4, algorithm)), expected
	}
	return ytBytes(4, ytJoin(ytBytes(4, sig), ytBytes(5, iv), ytUint(6, algorithm))), ct, expected
}

func frame(typ uint32, data []byte) []byte {
	out := appendUMPInt(nil, typ)
	out = appendUMPInt(out, uint32(len(data)))
	return append(out, data...)
}

type testFrame struct {
	typ  uint32
	data []byte
}

func frames(t testing.TB, data []byte) []testFrame {
	t.Helper()
	r := bytes.NewReader(data)
	var out []testFrame
	for r.Len() > 0 {
		var h [10]byte
		_, typ, size, err := readUMPHeader(r, &h)
		if err != nil {
			t.Fatal(err)
		}
		v := make([]byte, size)
		if _, err = io.ReadFull(r, v); err != nil {
			t.Fatal(err)
		}
		out = append(out, testFrame{typ, v})
	}
	return out
}

func decryptedPart(t testing.TB, kind, algorithm uint64, header, data []byte) []byte {
	t.Helper()
	var iv, sig, ct []byte
	if kind == 25 {
		ct, _, _ = fieldBytes(data, 1)
		sig, _, _ = fieldBytes(data, 2)
		iv, _, _ = fieldBytes(data, 3)
	} else {
		params, _, _ := fieldBytes(header, 4)
		ct = data
		sig, _, _ = fieldBytes(params, 4)
		iv, _, _ = fieldBytes(params, 5)
	}
	if bytes.Equal(iv, bytes.Repeat([]byte{0x42}, 16)) {
		t.Fatal("rewrite reused the upstream IV")
	}
	return testDecrypt(t, ct, iv, sig, algorithm)
}

func TestOnesieEncryptedRoundTrip(t *testing.T) {
	for _, kind := range []uint64{0, 25} {
		for _, algorithm := range []uint64{0, 1, 2} {
			t.Run(fmt.Sprintf("%d/%d", kind, algorithm), func(t *testing.T) {
				h, d, want := testOnesie(t, kind, algorithm, true)
				input := ytJoin(frame(10, h), frame(11, d), frame(21, []byte("unaltered media")), frame(55, []byte("opaque")))
				budget := membuffer.NewBudget(128 << 20)
				body := newUMPBody(t.Context(), io.NopCloser(bytes.NewReader(input)), budget, testKey)
				got, err := io.ReadAll(body)
				if err != nil {
					t.Fatal(err)
				}
				if err = body.Close(); err != nil {
					t.Fatal(err)
				}
				parts := frames(t, got)
				if len(parts) != 4 {
					t.Fatal(len(parts))
				}
				plain := decryptedPart(t, kind, algorithm, parts[0].data, parts[1].data)
				if !bytes.Equal(plain, want) {
					t.Fatalf("plaintext %x != %x", plain, want)
				}
				if string(parts[2].data) != "unaltered media" || string(parts[3].data) != "opaque" {
					t.Fatal("media was modified")
				}
				if budget.Status().Used != 0 {
					t.Fatal(budget.Status())
				}
			})
		}
	}
}

func TestUMPNoChangeAndFailureReplay(t *testing.T) {
	h, d, _ := testOnesie(t, 25, 1, true)
	bad := bytes.Clone(d)
	bad[len(bad)/2] ^= 0x10
	cleanH, cleanD, _ := testOnesie(t, 25, 1, false)
	for name, input := range map[string][]byte{
		"clean":             ytJoin(frame(10, cleanH), frame(11, cleanD)),
		"bad_hmac":          ytJoin(frame(10, h), frame(11, bad)),
		"interleaved":       ytJoin(frame(10, h), frame(21, []byte("media")), frame(11, d)),
		"unknown":           ytJoin(frame(10, ytUint(1, 42)), frame(11, []byte("opaque"))),
		"truncated_header":  {0xf0, 1, 2},
		"truncated_payload": ytJoin(frame(10, h), []byte{11, 100, 1, 2}),
	} {
		t.Run(name, func(t *testing.T) {
			budget := membuffer.NewBudget(128 << 20)
			b := newUMPBody(t.Context(), io.NopCloser(bytes.NewReader(input)), budget, testKey)
			got, err := io.ReadAll(b)
			b.Close()
			if !bytes.Equal(got, input) {
				t.Fatalf("replay lost data: %x != %x (%v)", got, input, err)
			}
			if budget.Status().Used != 0 {
				t.Fatal(budget.Status())
			}
		})
	}
	input := ytJoin(frame(10, h), frame(11, d), frame(21, []byte("media")))
	for _, limit := range []int64{1, int64(len(h)), int64(len(h) + len(d)), 1 << 20} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			budget := membuffer.NewBudget(limit)
			b := newUMPBody(t.Context(), io.NopCloser(bytes.NewReader(input)), budget, testKey)
			got, err := io.ReadAll(b)
			b.Close()
			if err != nil || !bytes.Equal(got, input) {
				t.Fatalf("low budget did not replay original data: %v", err)
			}
			if budget.Status().Used != 0 {
				t.Fatal(budget.Status())
			}
		})
	}
}

type fragmentReader struct {
	r    io.Reader
	size int
}

func (r fragmentReader) Read(p []byte) (int, error) { return r.r.Read(p[:min(len(p), r.size)]) }

type trailingErrorReader struct {
	data []byte
	err  error
}

func (r *trailingErrorReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, r.err
	}
	return n, nil
}

func TestUMPFragmentedReadsAndTerminalError(t *testing.T) {
	h, d, want := testOnesie(t, 25, 0, true)
	input := ytJoin(frame(10, h), frame(11, d), frame(21, []byte("media")))
	for _, size := range []int{1, 2, 7, 32} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			budget := membuffer.NewBudget(128 << 20)
			b := newUMPBody(t.Context(), io.NopCloser(fragmentReader{bytes.NewReader(input), size}), budget, testKey)
			got, err := io.ReadAll(b)
			b.Close()
			if err != nil {
				t.Fatal(err)
			}
			parts := frames(t, got)
			if !bytes.Equal(decryptedPart(t, 25, 0, parts[0].data, parts[1].data), want) {
				t.Fatal("rewrite failed with fragmented reads")
			}
			if budget.Status().Used != 0 {
				t.Fatal(budget.Status())
			}
		})
	}
	failure := errors.New("upstream failed")
	for _, input := range [][]byte{frame(21, []byte("media")), {21, 1}, frame(10, h)} {
		budget := membuffer.NewBudget(128 << 20)
		b := newUMPBody(t.Context(), io.NopCloser(&trailingErrorReader{input, failure}), budget, testKey)
		got, err := io.ReadAll(b)
		b.Close()
		if !bytes.Equal(got, input) || !errors.Is(err, failure) {
			t.Fatalf("terminal error was lost: %x %v", got, err)
		}
		if budget.Status().Used != 0 {
			t.Fatal(budget.Status())
		}
	}
}

func TestUMPIntegers(t *testing.T) {
	for _, tc := range []struct {
		v    uint32
		wire []byte
	}{{0, []byte{0}}, {127, []byte{127}}, {128, []byte{0x80, 2}}, {16383, []byte{0xbf, 0xff}}, {16384, []byte{0xc0, 0, 2}}, {1 << 21, []byte{0xe0, 0, 0, 2}}, {1 << 28, []byte{0xf0, 0, 0, 0, 0x10}}, {math.MaxUint32, []byte{0xf0, 255, 255, 255, 255}}} {
		got := appendUMPInt(nil, tc.v)
		if !bytes.Equal(got, tc.wire) || decodeUMPInt(tc.wire) != tc.v {
			t.Fatalf("%d: %x", tc.v, got)
		}
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

type countingReader struct {
	r io.Reader
	n int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, e := r.r.Read(p)
	r.n += int64(n)
	return n, e
}

func TestUMPMediaStreamsWithoutBuffering(t *testing.T) {
	for _, size := range []uint32{1 << 20, 32 << 20} {
		header := appendUMPInt([]byte{21}, size)
		source := &countingReader{r: io.MultiReader(bytes.NewReader(header), io.LimitReader(zeroReader{}, int64(size)))}
		budget := membuffer.NewBudget(1)
		b := newUMPBody(t.Context(), io.NopCloser(source), budget, testKey)
		var first [32]byte
		n, err := b.Read(first[:])
		if err != nil || n != len(header) || source.n != int64(len(header)) {
			t.Fatalf("media was buffered ahead of demand: %d/%d %v", n, source.n, err)
		}
		count, err := io.Copy(io.Discard, b)
		b.Close()
		if err != nil || count != int64(size) {
			t.Fatal(count, err)
		}
		if budget.Status().Peak != 0 || budget.Status().Used != 0 {
			t.Fatal(budget.Status())
		}
	}
}

func TestUMPConcurrentClose(t *testing.T) {
	r, w := io.Pipe()
	b := newUMPBody(t.Context(), r, membuffer.NewBudget(1024), testKey)
	var wg sync.WaitGroup
	wg.Go(func() { var p [32]byte; _, _ = b.Read(p[:]) })
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b.Close()
	w.Close()
	wg.Wait()
}

func TestUMPCancellationReleasesBudget(t *testing.T) {
	h, d, _ := testOnesie(t, 25, 0, true)
	budget := membuffer.NewBudget(128 << 20)
	ctx, cancel := context.WithCancel(t.Context())
	b := newUMPBody(ctx, io.NopCloser(bytes.NewReader(ytJoin(frame(10, h), frame(11, d)))), budget, testKey)
	var first [1]byte
	if _, err := b.Read(first[:]); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := b.Read(first[:]); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	b.Close()
	if budget.Status().Used != 0 {
		t.Fatal(budget.Status())
	}
}

func FuzzUMP(f *testing.F) {
	f.Add(frame(21, []byte("media")))
	f.Add([]byte{10, 1, 0})
	f.Add([]byte{0xf0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			t.Skip()
		}
		budget := membuffer.NewBudget(256 << 10)
		b := newUMPBody(t.Context(), io.NopCloser(bytes.NewReader(data)), budget, keyMaterial{})
		got, _ := io.ReadAll(b)
		b.Close()
		if !bytes.Equal(got, data) {
			t.Fatal("unauthenticated data was not replayed in full")
		}
		if budget.Status().Used != 0 {
			t.Fatal(budget.Status())
		}
	})
}

func BenchmarkUMPMedia(b *testing.B) {
	for _, tc := range []struct {
		name  string
		size  int
		parts int
	}{{"1MiB", 1 << 20, 1}, {"32MiB", 32 << 20, 1}, {"16x64KiB", 64 << 10, 16}} {
		b.Run(tc.name, func(b *testing.B) {
			data := bytes.Repeat(frame(21, make([]byte, tc.size)), tc.parts)
			buffer := make([]byte, 32<<10)
			budget := membuffer.NewBudget(128 << 20)
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			for b.Loop() {
				body := newUMPBody(b.Context(), io.NopCloser(bytes.NewReader(data)), budget, testKey)
				_, err := io.CopyBuffer(struct{ io.Writer }{io.Discard}, body, buffer)
				body.Close()
				if err != nil {
					b.Fatal(err)
				}
			}
			if budget.Status().Peak != 0 {
				b.Fatal("media used body buffering", budget.Status())
			}
		})
	}
}

func BenchmarkOnesieControl(b *testing.B) {
	h, d, _ := testOnesie(b, 25, 1, true)
	data := ytJoin(frame(10, h), frame(11, d))
	budget := membuffer.NewBudget(128 << 20)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		body := newUMPBody(b.Context(), io.NopCloser(bytes.NewReader(data)), budget, testKey)
		_, err := io.Copy(io.Discard, body)
		body.Close()
		if err != nil {
			b.Fatal(err)
		}
	}
}
