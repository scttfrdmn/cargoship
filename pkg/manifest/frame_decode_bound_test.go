package manifest

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"runtime"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBatchRestore_FrameDecodeIsBoundedByItsRecordedSize pins #1430: the
// random-access restore decoded a frame with DecodeAll and its default 64 GiB
// cap, so a few KB frame recorded as 2,048 bytes decoded to everything it held,
// in memory, and the restore still succeeded. The decode is now bounded by the
// frame's recorded uncompressed size, which it must match exactly.
func TestBatchRestore_FrameDecodeIsBoundedByItsRecordedSize(t *testing.T) {
	const bomb = 256 << 20
	small := framedFile{"data/small.txt", []byte("cargoship-test 1430 small file\n")}

	var comp bytes.Buffer
	enc, err := zstd.NewWriter(&comp, zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	tw := tar.NewWriter(enc)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: small.name, Mode: 0o644, Size: int64(len(small.content)), Typeflag: tar.TypeReg}))
	_, err = tw.Write(small.content)
	require.NoError(t, err)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "data/zeros", Mode: 0o644, Size: bomb, Typeflag: tar.TypeReg}))
	zeros := make([]byte, 1<<20)
	for range bomb / len(zeros) {
		_, err = tw.Write(zeros)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, enc.Close())
	chunk := comp.Bytes()
	require.Less(t, len(chunk), 1<<20, "the frame must be small and decode to far more")

	frames := []FrameEntry{{CompressedOffset: 0, CompressedSize: int64(len(chunk)), UncompressedOffset: 0,
		UncompressedSize: 2048, Checksum: sha256hex(chunk)}}
	m := framedManifest("backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst", []framedFile{small}, frames,
		map[string]int64{small.name: 512})
	m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
	m.Chunks[0].CompressedSize = int64(len(chunk))
	require.NotNil(t, findFrame(frames, 512, int64(len(small.content))), "the frame path must take the file")

	dest := t.TempDir()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	stats, err := NewSelectiveExtractor(m, &rangeDownloader{object: chunk, honorRange: true}, 0).
		BatchRestore(context.Background(), []string{small.name}, dest)
	runtime.ReadMemStats(&after)
	require.NoError(t, err)

	// Decoding the whole frame allocates at least the bomb. The bounded decode
	// allocates a fixed amount set by frameDecodeFloor, whatever the frame
	// holds: about 33 MB, and about 49 MB under -race, where sync.Pool drops
	// what it is given.
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("allocated %d bytes", allocated)
	assert.Less(t, allocated, uint64(bomb/2), "restoring one 31-byte file allocated %d bytes", allocated)
	assert.Zero(t, stats.Restored, "a frame that decodes to more than its recorded size was used")
	assert.Equal(t, int64(1), stats.Failed)
	assert.True(t, hasReason(stats, "2048"), "the reason must give the recorded size: %v", stats.Errors)
	entries, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	assert.Empty(t, entries)
}

// TestDecodeZstdFrame_SizeMustMatch pins the other half of #1430: a frame must
// decode to exactly its recorded size, shorter or longer.
func TestDecodeZstdFrame_SizeMustMatch(t *testing.T) {
	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	frame := enc.EncodeAll(bytes.Repeat([]byte("z"), 4096), nil)

	raw, err := decodeZstdFrame(frame, 4096)
	require.NoError(t, err)
	assert.Len(t, raw, 4096)
	for _, recorded := range []int64{4095, 4097, 1, 0, -1} {
		_, err := decodeZstdFrame(frame, recorded)
		assert.Error(t, err, "a 4096-byte frame recorded as %d was accepted", recorded)
	}
}

// TestDecodeZstdFrame_SmallStreamedFrames: a frame written by a streaming
// encoder, as the archiver writes them, declares the encoder's window (4 or 8
// MiB) however little it holds. A bound at the frame's own size refused them
// ("window size exceeded"), so the bound never goes below frameDecodeFloor.
func TestDecodeZstdFrame_SmallStreamedFrames(t *testing.T) {
	for _, n := range []int{1000, 300 << 10, 3 << 20} {
		for _, level := range []zstd.EncoderLevel{zstd.SpeedFastest, zstd.SpeedDefault, zstd.SpeedBetterCompression, zstd.SpeedBestCompression} {
			data := bytes.Repeat([]byte("cargoship-test 1430 "), n/20+1)[:n]
			var out bytes.Buffer
			enc, err := zstd.NewWriter(&out, zstd.WithEncoderLevel(level))
			require.NoError(t, err)
			_, err = enc.Write(data)
			require.NoError(t, err)
			require.NoError(t, enc.Close())

			raw, err := decodeZstdFrame(out.Bytes(), int64(n))
			require.NoError(t, err, "%d bytes at %v", n, level)
			assert.True(t, bytes.Equal(data, raw), "%d bytes at %v", n, level)
		}
	}
}
