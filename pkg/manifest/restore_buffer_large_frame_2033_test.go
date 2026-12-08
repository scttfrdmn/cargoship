package manifest

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// halfCompressible2033 is size bytes that zstd compresses to about half:
// each 4 KiB is 2 KiB of random bytes, then 2 KiB of zeros.
func halfCompressible2033(size int64) []byte {
	data := make([]byte, size)
	r := rand.NewChaCha8([32]byte{20, 33, 2})
	for off := int64(0); off < size; off += 4096 {
		_, _ = r.Read(data[off:min(off+2048, size)]) // never fails
	}
	return data
}

// TestDecodeStart pins how much of a frame's recorded size its decode
// allocates at once (#2033 review round 2, Low 2): all of it when the
// frame's reservation is within the cap, the cap included, and at most
// maxBufferedObject for a frame reserved alone past the cap, whose recorded
// size nothing bounds (#1430).
func TestDecodeStart(t *testing.T) {
	const capBytes = int64(maxBufferedBytes)
	for _, c := range []struct {
		name                  string
		size, reserved, limit int64
		want                  int64
	}{
		{"within the cap", 96 << 20, 139 << 20, capBytes, 96 << 20},
		{"exactly the cap", 160 << 20, capBytes, capBytes, 160 << 20},
		{"a test's cap", 3 << 20, 5 << 20, 6 << 20, 3 << 20},
		{"alone past the cap, a large recorded size", 1 << 30, 1<<30 + 4096, capBytes, maxBufferedObject},
		{"alone past the cap, by a whole chunk's answer", 16 << 20, 300 << 20, capBytes, 16 << 20},
		{"alone past a test's cap", 100 << 20, 101 << 20, 1 << 20, maxBufferedObject},
	} {
		assert.Equal(t, c.want, decodeStart(c.size, c.reserved, c.limit), c.name)
	}
}

// TestBatchRestore_AFrameRecordedHugeIsNotAllocated: a frame whose recorded
// decoded size, which a crafted manifest sets, takes its reservation past
// the cap is reserved alone, and its decode doesn't allocate the recorded
// size at once (#1430). The decode refuses the frame, which decodes to far
// less, having allocated less than twice maxBufferedObject for the restore.
func TestBatchRestore_AFrameRecordedHugeIsNotAllocated(t *testing.T) {
	m, store, targets := framedChunks2033(t, 1, 1, 64<<10, true)
	fr := fileFrame2033(m, 0)
	fr.UncompressedSize = 1 << 30
	require.NotNil(t, fileFrame2033(m, 0), "the file is still restored from its frame")
	se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	stats, err := se.BatchRestore(restoreCtx(t), targets, t.TempDir())
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	assert.Zero(t, stats.Restored)
	assert.Equal(t, int64(1), stats.Failed)
	assert.True(t, hasReason(stats, "the frame index records 1073741824"), "%v", stats.Errors)
	assert.Equal(t, fr.CompressedSize+fr.UncompressedSize, se.bufferedPeak.Load(), "reserved alone, past the cap")
	allocated := after.TotalAlloc - before.TotalAlloc
	assert.Less(t, allocated, uint64(2*maxBufferedObject), "allocated %d bytes to restore a 64 KiB frame", allocated)
}

// TestBatchRestore_ALargeFrameHoldsNoMoreThanItsReservation pins #2033 review
// round 2's Low 2. A frame group reserves its frame's compressed and decoded
// bytes, but decoded a frame over maxBufferedObject into a buffer that
// started at 64 MiB and grew by about a quarter at a time, as the archiver's
// streamed frames declare no size. A 96 MiB frame reserved 139 MiB and
// allocated 244 MiB to decode; a 160 MiB frame reserved 232 MiB and
// allocated 721 MiB (aff52d6). A reservation within the cap bounds the
// frame's recorded size, so its decode buffer is now that size at once.
//
// The frames are of data that compresses to about half, so each reservation
// fits the cap; the frame is restored with nothing else in flight. The heap
// may pass the reservation by a quarter, for the decoder's own state and
// the file's writes. It restores frames of up to 160 MiB, so -short skips it.
func TestBatchRestore_ALargeFrameHoldsNoMoreThanItsReservation(t *testing.T) {
	if testing.Short() {
		t.Skip("restores frames of up to 160 MiB")
	}
	for _, size := range []int64{96 << 20, 160 << 20} {
		t.Run(fmt.Sprintf("one %d MiB frame", size>>20), func(t *testing.T) {
			data := halfCompressible2033(size)
			files := []framedFile{{name: "big/frame.raw", content: data}}
			const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
			chunk, frames, offsets := buildStdlibFramedChunk(t, files, size)
			m := framedManifest(key, files, frames, offsets)
			m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
			m.Chunks[0].CompressedSize = int64(len(chunk))
			m.Files[0].Checksum = sha256hexIndep(data)
			fr := fileFrame2033(m, 0)
			require.NotNil(t, fr, "the file must be restored from its frame")
			reserved := fr.CompressedSize + fr.UncompressedSize
			require.LessOrEqual(t, reserved, int64(maxBufferedBytes), "the test needs a reservation within the cap")

			store := &frameStore2033{objects: map[string][]byte{key: chunk}, honor: true}
			se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket")
			var stats *RestoreStats
			var err error
			dest := t.TempDir()
			peak := heapPeak(func() { stats, err = se.BatchRestore(heapCtx(t), []string{files[0].name}, dest) })
			require.NoError(t, err)
			require.Equal(t, int64(1), stats.Restored, "%v", stats.Errors)
			assert.Equal(t, reserved, se.bufferedPeak.Load(), "the frame's compressed and decoded bytes")
			limit := uint64(reserved + reserved/4)
			t.Logf("peak heap above the start: %.1f MiB, reserved %.1f MiB (limit %.1f MiB)",
				float64(peak)/(1<<20), float64(reserved)/(1<<20), float64(limit)/(1<<20))
			assert.Less(t, peak, limit, "the restore held %.1f MiB for a reservation of %.1f MiB",
				float64(peak)/(1<<20), float64(reserved)/(1<<20))
			// data is read last, so it stays live through the restore: let go
			// of, it would be collected meanwhile and hide as much of the peak.
			got, err := os.ReadFile(filepath.Join(dest, "big", "frame.raw"))
			require.NoError(t, err)
			assert.True(t, bytes.Equal(data, got), "the frame's file restored intact")
		})
	}
}
