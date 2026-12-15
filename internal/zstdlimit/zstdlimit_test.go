package zstdlimit

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"runtime"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// crafted is #2303's 10-byte frame: window descriptor 0x98 declares a
// 512 MiB window, and one raw block holds "x".
var crafted = []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x98, 0x09, 0x00, 0x00, 'x'}

// craftedSingle is a single-segment frame that declares a content size of
// 1 GiB in place of a window, and holds one raw block, "x".
var craftedSingle = []byte{0x28, 0xb5, 0x2f, 0xfd, 0xe0, 0, 0, 0, 0x40, 0, 0, 0, 0, 0x09, 0x00, 0x00, 'x'}

// totalAlloc returns the bytes fn allocated.
func totalAlloc(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// readAll decodes src with dec as a stream.
func readAll(dec *zstd.Decoder, src []byte) ([]byte, error) {
	if err := dec.Reset(bytes.NewReader(src)); err != nil {
		return nil, err
	}
	return io.ReadAll(dec)
}

// TestNewReader_RefusesAWindowAboveTheBound pins #2303: the default decoder
// decoded the 10-byte frame to "x" and allocated its 512 MiB window to do
// it (klauspost/compress v1.20.5). A bounded decoder refuses the frame, and
// a single-segment one whose content size stands in for its window, at
// once, allocating almost nothing, as a stream and through DecodeAll, at
// either bound.
func TestNewReader_RefusesAWindowAboveTheBound(t *testing.T) {
	// The baseline, of the default decoder, is logged, not asserted: it is
	// the library's behaviour, which an update may change, and it allocates
	// 512 MiB, so a -short or race run leaves it out.
	if !testing.Short() {
		var got []byte
		alloc := totalAlloc(func() {
			dec, err := zstd.NewReader(nil)
			require.NoError(t, err)
			defer dec.Close()
			got, err = readAll(dec, crafted)
			require.NoError(t, err)
		})
		t.Logf("the default decoder decoded the frame to %q and allocated %d MiB", got, alloc>>20)
	}

	for name, open := range map[string]func(io.Reader, ...zstd.DOption) (*zstd.Decoder, error){
		"NewReader": NewReader, "NewForeignReader": NewForeignReader,
	} {
		for frame, src := range map[string][]byte{"512 MiB window": crafted, "1 GiB single segment": craftedSingle} {
			for _, concurrency := range []int{1, 4} {
				t.Run(fmt.Sprintf("%s/%s/concurrency %d", name, frame, concurrency), func(t *testing.T) {
					var streamErr, allErr error
					alloc := totalAlloc(func() {
						dec, err := open(nil, zstd.WithDecoderConcurrency(concurrency))
						require.NoError(t, err)
						defer dec.Close()
						_, streamErr = readAll(dec, src)
						_, allErr = dec.DecodeAll(src, nil)
					})
					assert.True(t, IsWindowError(streamErr), "the stream is refused for its window: %v", streamErr)
					assert.True(t, IsWindowError(allErr), "DecodeAll refuses it too: %v", allErr)
					assert.Less(t, alloc, uint64(16<<20), "a refused frame allocated %d MiB", alloc>>20)
				})
			}
		}
	}
}

// compressible is size bytes of random lines that repeat at distances up
// to several MiB, so an encoder uses its whole window on them.
func compressible(size int) []byte {
	rng := rand.New(rand.NewChaCha8([32]byte{'z', 's', 't', 'd', '-', '2', '3', '0', '3'}))
	lines := make([]string, 1<<16)
	for i := range lines {
		lines[i] = fmt.Sprintf("cargoship-test 2303 line %d %x\n", i, rng.Uint64())
	}
	var b bytes.Buffer
	for b.Len() < size {
		b.WriteString(lines[rng.IntN(len(lines))])
	}
	return b.Bytes()[:size]
}

// TestChunkWindow_CoversEveryEncoderLevel: CargoShip's writers set only an
// encoder level, so each level's default window, streamed or encoded whole,
// is at most ChunkWindow, and what it writes, three times the bound, decodes
// through NewReader as a stream and, with the output cap raised, through
// DecodeAll. A library update that raised a level's window fails here.
func TestChunkWindow_CoversEveryEncoderLevel(t *testing.T) {
	data := compressible(3 * ChunkWindow)
	small := data[:64<<10]
	for _, level := range []zstd.EncoderLevel{zstd.SpeedFastest, zstd.SpeedDefault, zstd.SpeedBetterCompression, zstd.SpeedBestCompression} {
		t.Run(level.String(), func(t *testing.T) {
			var streamed bytes.Buffer
			enc, err := zstd.NewWriter(&streamed, zstd.WithEncoderLevel(level))
			require.NoError(t, err)
			_, err = enc.Write(data)
			require.NoError(t, err)
			require.NoError(t, enc.Close())
			whole := enc.EncodeAll(data, nil)
			smallWhole := enc.EncodeAll(small, nil)

			for name, frame := range map[string][]byte{"streamed": streamed.Bytes(), "encoded whole": whole, "small, encoded whole": smallWhole} {
				w, ok := FrameWindow(frame)
				require.True(t, ok, "%s is a frame", name)
				assert.LessOrEqual(t, w, uint64(ChunkWindow), "%s declares a %d MiB window", name, w>>20)
			}

			dec, err := NewReader(nil)
			require.NoError(t, err)
			defer dec.Close()
			got, err := readAll(dec, streamed.Bytes())
			require.NoError(t, err)
			assert.True(t, bytes.Equal(data, got), "the stream decodes, %d bytes of %d", len(got), len(data))

			all, err := NewReader(nil, zstd.WithDecoderMaxMemory(uint64(len(data))))
			require.NoError(t, err)
			defer all.Close()
			got, err = all.DecodeAll(whole, nil)
			require.NoError(t, err)
			assert.True(t, bytes.Equal(data, got), "DecodeAll decodes, with its output cap raised")
		})
	}
}

// TestNewReader_ChunkAndForeignBounds: a window above ChunkWindow, which no
// CargoShip writer declares, is refused for a chunk, and decoded for an
// archive a user migrates, as `zstd --long` writes one.
func TestNewReader_ChunkAndForeignBounds(t *testing.T) {
	const window = 4 * ChunkWindow
	data := compressible(1 << 20)
	var out bytes.Buffer
	enc, err := zstd.NewWriter(&out, zstd.WithWindowSize(window), zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	_, err = enc.Write(data)
	require.NoError(t, err)
	require.NoError(t, enc.Close())
	w, ok := FrameWindow(out.Bytes())
	require.True(t, ok)
	require.Equal(t, uint64(window), w, "a stream declares its encoder's whole window")

	dec, err := NewReader(nil)
	require.NoError(t, err)
	defer dec.Close()
	_, err = readAll(dec, out.Bytes())
	assert.True(t, IsWindowError(err), "a chunk's decoder refuses it: %v", err)

	foreign, err := NewForeignReader(nil)
	require.NoError(t, err)
	defer foreign.Close()
	got, err := readAll(foreign, out.Bytes())
	require.NoError(t, err)
	assert.True(t, bytes.Equal(data, got))
}

// TestFrameWindow reads the window a frame header declares.
func TestFrameWindow(t *testing.T) {
	for _, tc := range []struct {
		name string
		hdr  []byte
		want uint64
		ok   bool
	}{
		{"#2303's frame", crafted, 512 << 20, true},
		{"8 MiB", []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 13 << 3}, 8 << 20, true},
		{"256 MiB", []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 18 << 3}, 256 << 20, true},
		{"1.25 MiB, with a mantissa", []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 10<<3 | 2}, 1<<20 + 2*(1<<17), true},
		{"single segment, 8-byte size", craftedSingle, 1 << 30, true},
		{"single segment, 1-byte size", []byte{0x28, 0xb5, 0x2f, 0xfd, 0x20, 200}, 200, true},
		{"single segment, 2-byte size", []byte{0x28, 0xb5, 0x2f, 0xfd, 0x60, 0x00, 0x01}, 256 + 256, true},
		{"single segment, 4-byte dictionary ID", []byte{0x28, 0xb5, 0x2f, 0xfd, 0x23, 1, 2, 3, 4, 99}, 99, true},
		{"truncated", []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00}, 0, false},
		{"not a frame", []byte("cargoship"), 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := FrameWindow(tc.hdr)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestForeignWindowError names the window and the way past it, and leaves
// any other error as it is.
func TestForeignWindowError(t *testing.T) {
	err := ForeignWindowError(fmt.Errorf("read: %w", zstd.ErrWindowSizeExceeded), 256<<20)
	assert.ErrorIs(t, err, zstd.ErrWindowSizeExceeded)
	assert.ErrorContains(t, err, "a 256 MiB zstd window, above the 128 MiB")
	assert.ErrorContains(t, err, "zstd -d --long=31")
	assert.ErrorContains(t, ForeignWindowError(zstd.ErrDecoderSizeExceeded, 0), "declares a zstd window")
	other := io.ErrUnexpectedEOF
	assert.Equal(t, other, ForeignWindowError(other, 256<<20))
}
