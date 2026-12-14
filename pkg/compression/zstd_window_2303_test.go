package compression

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// longWindowStream is data written by a zstd encoder with a 32 MiB window,
// as `zstd --long=25` writes one: above MaxZstdWindow, within
// MaxForeignZstdWindow.
func longWindowStream(t *testing.T, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	enc, err := zstd.NewWriter(&out, zstd.WithWindowSize(32<<20), zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// sample is size bytes of numbered lines.
func sample(size int) []byte {
	var b bytes.Buffer
	for i := 0; b.Len() < size; i++ {
		fmt.Fprintf(&b, "cargoship-test 2303 compression line %d\n", i%50000)
	}
	return b.Bytes()[:size]
}

// TestDecompress_ZstdWindowBounds pins #2303 for the public Compressor:
// NewCompressor's Decompress takes what Compress writes, at every level and
// three times the bound, and refuses a stream whose window is above
// MaxZstdWindow, without allocating it. NewForeignDecompressor decodes such
// a stream.
func TestDecompress_ZstdWindowBounds(t *testing.T) {
	data := sample(3 * MaxZstdWindow)
	for _, level := range []Level{LevelFastest, LevelFast, LevelDefault, LevelBetter, LevelBest} {
		c, err := NewCompressor(AlgorithmZstd, level)
		if err != nil {
			t.Fatal(err)
		}
		compressed, _, err := c.Compress(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		r, err := c.Decompress(compressed)
		if err != nil {
			t.Fatalf("level %d: its own output didn't decompress: %v", level, err)
		}
		got, _ := io.ReadAll(r)
		if !bytes.Equal(data, got) {
			t.Fatalf("level %d: decompressed %d bytes, want %d", level, len(got), len(data))
		}
	}

	long := longWindowStream(t, data[:1<<20])
	c, err := NewCompressor(AlgorithmZstd, LevelDefault)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Decompress(bytes.NewReader(long))
	if !errors.Is(err, zstd.ErrWindowSizeExceeded) && !errors.Is(err, zstd.ErrDecoderSizeExceeded) {
		t.Fatalf("a 32 MiB window decompressed through NewCompressor: %v", err)
	}

	f, err := NewForeignDecompressor(AlgorithmZstd, LevelDefault)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.Decompress(bytes.NewReader(long))
	if err != nil {
		t.Fatalf("NewForeignDecompressor refused a 32 MiB window: %v", err)
	}
	got, _ := io.ReadAll(r)
	if !bytes.Equal(data[:1<<20], got) {
		t.Fatalf("decompressed %d bytes, want %d", len(got), 1<<20)
	}
}
