// SPDX-License-Identifier: AGPL-3.0-only

package youtube

import (
	"bytes"
	"compress/flate"
	"compress/zlib"
	"io"
	"testing"

	"github.com/daeuniverse/dae/pkg/membuffer"
)

func TestDeflateAndCodecLimits(t *testing.T) {
	plain := []byte("minimal compressed control data")
	for _, raw := range []bool{false, true} {
		var out bytes.Buffer
		var writer io.WriteCloser
		if raw {
			writer, _ = flate.NewWriter(&out, flate.BestSpeed)
		} else {
			writer = zlib.NewWriter(&out)
		}
		writer.Write(plain)
		writer.Close()
		budget := membuffer.NewBudget(128 << 20)
		w := &workspace{ctx: t.Context(), budget: budget}
		got, err := decodeContent(out.Bytes(), "deflate", w)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatal(err)
		}
		w.close()
		if budget.Status().Used != 0 {
			t.Fatal(budget.Status())
		}
	}
	bomb := testCompress(t, bytes.Repeat([]byte{0}, maxBody+1), 1)
	budget := membuffer.NewBudget(128 << 20)
	w := &workspace{ctx: t.Context(), budget: budget}
	if _, err := decodeContent(bomb, "gzip", w); err == nil {
		t.Fatal("decompression exceeded the body limit")
	}
	w.close()
	if budget.Status().Used != 0 {
		t.Fatal(budget.Status())
	}
	for _, algorithm := range []string{"zstd", "gzip, br"} {
		w := ytWorkspace(t, 128<<20)
		if _, err := decodeContent(plain, algorithm, w); err == nil {
			t.Fatal(algorithm)
		}
	}
	if _, err := brotliWorkspace([]byte{0x11}); err == nil {
		t.Fatal("large window was accepted")
	}
}

func TestOnesieInvalidCryptoReplay(t *testing.T) {
	header, data, _ := testOnesie(t, 25, 0, true)
	for _, field := range []int{1, 2, 3, 4} {
		w := ytWorkspace(t, 128<<20)
		invalid, _, err := transformWire(data, func(f wireField) ([]byte, bool, error) {
			if int(f.number) != field {
				return nil, false, nil
			}
			if field == 4 {
				return ytUint(4, 99), true, nil
			}
			return ytBytes(f.number, []byte{1}), true, nil
		}, w)
		if err != nil {
			t.Fatal(err)
		}
		_, _, changed, err := rewriteOnesie(header, invalid, testKey, w)
		if err == nil || changed {
			t.Fatal("invalid crypto parameters were accepted", field)
		}
	}
}

func FuzzOnesieEnvelope(f *testing.F) {
	for _, kind := range []uint64{0, 25} {
		h, d, _ := testOnesie(f, kind, 1, true)
		f.Add(h, d)
	}
	f.Fuzz(func(t *testing.T, h, d []byte) {
		if len(h) > maxHeader || len(d) > 64<<10 {
			t.Skip()
		}
		beforeH, beforeD := bytes.Clone(h), bytes.Clone(d)
		budget := membuffer.NewBudget(128 << 20)
		w := &workspace{ctx: t.Context(), budget: budget}
		nh, nd, changed, err := rewriteOnesie(h, d, testKey, w)
		if err != nil && changed {
			t.Fatal("rewrite was committed despite an error")
		}
		if changed && (len(nh) > maxBody || len(nd) > maxBody) {
			t.Fatal("output exceeded the limit")
		}
		if !bytes.Equal(h, beforeH) || !bytes.Equal(d, beforeD) {
			t.Fatal("original ciphertext was modified")
		}
		w.close()
		if budget.Status().Used != 0 {
			t.Fatal(budget.Status())
		}
	})
}

func BenchmarkMediaBaseline(b *testing.B) {
	data := frame(21, make([]byte, 1<<20))
	buffer := make([]byte, 32<<10)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		r := struct{ io.Reader }{bytes.NewReader(data)}
		_, err := io.CopyBuffer(struct{ io.Writer }{io.Discard}, r, buffer)
		if err != nil {
			b.Fatal(err)
		}
	}
}
