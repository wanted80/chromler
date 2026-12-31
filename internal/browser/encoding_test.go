package browser

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"github.com/wanted80/chromler/internal/model"
)

func TestStrictEncodings(t *testing.T) {
	raw := []byte("1234567890123456789")
	for name, newWriter := range map[string]func(io.Writer) io.WriteCloser{
		"br":      func(w io.Writer) io.WriteCloser { return brotli.NewWriter(w) },
		"deflate": func(w io.Writer) io.WriteCloser { return zlib.NewWriter(w) },
		"zstd": func(w io.Writer) io.WriteCloser {
			writer, err := zstd.NewWriter(w)
			if err != nil {
				t.Fatal(err)
			}
			return writer
		},
	} {
		t.Run(name, func(t *testing.T) {
			var b bytes.Buffer
			writer := newWriter(&b)
			if _, err := writer.Write(raw); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			got, err := decodeJSON(b.Bytes(), "x-chromler-"+name)
			if err != nil || !bytes.Equal(got, raw) {
				t.Fatalf("invalid stream %s %v", got, err)
			}
			for _, bad := range [][]byte{b.Bytes()[:b.Len()-1], append(b.Bytes(), []byte("junk")...)} {
				if _, err := decodeJSON(bad, "x-chromler-"+name); !errors.Is(err, invalidEncoding) {
					t.Errorf("accepted damaged %s", name)
				}
			}
		})
	}
	joined := append(compressed(raw[:8]), compressed(raw[8:])...)
	got, err := decodeJSON(joined, "x-chromler-gzip")
	if err != nil || !bytes.Equal(raw, got) {
		t.Fatalf("multiple gzip members: %s %v", got, err)
	}
	for _, bad := range [][]byte{joined[:len(joined)-8], append(joined, 0, 'j', 'u', 'n', 'k')} {
		if _, err := decodeJSON(bad, "x-chromler-gzip"); !errors.Is(err, invalidEncoding) {
			t.Error("accepted damaged gzip")
		}
	}
	for _, encoding := range []string{"gzip", "br", "deflate", "zstd", "x-chromler-unsupported"} {
		if _, err := decodeJSON(raw, encoding); !errors.Is(err, invalidEncoding) {
			t.Errorf("accepted unverified encoding %s", encoding)
		}
	}
	oversized := bytes.Repeat([]byte(" "), model.MaxDocumentBytes+1)
	if _, err := decodeJSON(compressed(oversized), "x-chromler-gzip"); !errors.Is(err, tooLarge) {
		t.Error("accepted oversized decoded response")
	}
	if _, err := decodeJSON(oversized, "identity"); !errors.Is(err, tooLarge) {
		t.Error("accepted oversized encoded response")
	}
}

func TestGzipSizeIsOnlyAHint(t *testing.T) {
	raw := bytes.Repeat([]byte("1"), model.MaxDocumentBytes)
	encoded := compressed(raw)
	got, err := decodeJSON(encoded, "x-chromler-x-gzip")
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatal("document at size limit did not round-trip", err)
	}
	joined := append(encoded, compressed([]byte("2"))...)
	if _, err := decodeJSON(joined, "x-chromler-gzip"); !errors.Is(err, tooLarge) {
		t.Fatal("small final member bypassed the total limit", err)
	}
	bad := compressed([]byte("12345"))
	for _, size := range []uint32{0, 1, 1000, ^uint32(0)} {
		binary.LittleEndian.PutUint32(bad[len(bad)-4:], size)
		if _, err := decodeJSON(bad, "x-chromler-gzip"); !errors.Is(err, invalidEncoding) {
			t.Errorf("accepted incorrect size %d: %v", size, err)
		}
	}
	binary.LittleEndian.PutUint32(bad[len(bad)-4:], 5)
	bad[len(bad)-8] ^= 1
	if _, err := decodeJSON(bad, "x-chromler-gzip"); !errors.Is(err, invalidEncoding) {
		t.Fatal("accepted bad CRC with a correct size", err)
	}
}

func BenchmarkGzipFeed(b *testing.B) {
	raw := append(bytes.Repeat([]byte(`{"id":123,"name":"sample"},`), 40000), `null]`...)
	raw = append([]byte{'['}, raw...)
	encoded := compressed(raw)
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for b.Loop() {
		got, err := decodeJSON(encoded, "x-chromler-gzip")
		if err != nil || !bytes.Equal(raw, got) {
			b.Fatal("feed decoding mismatch", err)
		}
	}
}
