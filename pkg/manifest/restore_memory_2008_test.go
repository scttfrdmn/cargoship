package manifest

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// wholeObjects2008 builds a manifest of n objects that a restore reads whole,
// each holding files of its own, and the store that serves them:
//   - "tar": uncompressed chunks, as the archiver stores a chunk of mostly
//     already-compressed files (photos, video), with no frame index;
//   - "zstd": compressed chunks with no frame index (--frame-size 0, or a
//     release before format 2.1);
//   - "direct": one object per file, as direct mode stores them.
func wholeObjects2008(t *testing.T, shape string, n int) (*Manifest, *mockS3Client, []string, int64) {
	t.Helper()
	m := &Manifest{Version: ManifestVersion, UploadID: "u-2008", Bucket: "test-bucket", Prefix: "p",
		ChecksumAlgorithm: ChecksumAlgorithmSHA256}
	store := &mockS3Client{chunks: map[string][]byte{}}
	var targets []string
	var total int64
	for i := 0; i < n; i++ {
		files := make([]FileEntry, 3)
		contents := make([][]byte, len(files))
		for j := range files {
			contents[j] = bytes.Repeat([]byte(fmt.Sprintf("cargoship-2008 %s object %03d file %d|", shape, i, j)), 400)
			files[j] = FileEntry{Path: fmt.Sprintf("/src/d%03d/f%d.bin", i, j), Size: int64(len(contents[j])),
				ModTime: time.Now(), Checksum: sha256hexIndep(contents[j]), ChunkID: i}
		}
		if shape == "direct" {
			for j := range files {
				files[j].S3Key = fmt.Sprintf("uploads/u-2008/files/d%03d/f%d.bin", i, j)
				store.chunks["p/"+files[j].S3Key] = contents[j]
				total += int64(len(contents[j]))
				m.Files = append(m.Files, files[j])
				targets = append(targets, files[j].Path)
			}
			continue
		}
		var tarBuf bytes.Buffer
		tw := tar.NewWriter(&tarBuf)
		for j := range files {
			require.NoError(t, tw.WriteHeader(&tar.Header{Name: files[j].Path, Size: int64(len(contents[j])), Mode: 0o644}))
			_, err := tw.Write(contents[j])
			require.NoError(t, err)
		}
		require.NoError(t, tw.Close())
		key := fmt.Sprintf("uploads/u-2008/shard-0/chunk-%d.tar", i)
		body := tarBuf.Bytes()
		if shape == "zstd" {
			key += ".zst"
			var zb bytes.Buffer
			enc, err := zstd.NewWriter(&zb)
			require.NoError(t, err)
			_, err = enc.Write(body)
			require.NoError(t, err)
			require.NoError(t, enc.Close())
			body = zb.Bytes()
		}
		store.chunks["p/"+key] = body
		total += int64(len(body))
		chunk := ChunkEntry{ID: i, S3Key: key, FileCount: len(files), CompressedSize: int64(len(body))}
		for j := range files {
			files[j].S3Key = key
			chunk.FilePaths = append(chunk.FilePaths, files[j].Path)
			m.Files = append(m.Files, files[j])
			targets = append(targets, files[j].Path)
		}
		m.Chunks = append(m.Chunks, chunk)
	}
	m.TotalFiles, m.TotalChunks = int64(len(m.Files)), len(m.Chunks)
	return m, store, targets, total
}

// peakCached runs restore while it samples the bytes se's cache holds, and
// returns the most it saw, and what it holds after.
func peakCached(se *SelectiveExtractor, restore func()) (peak, after int64) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			if s := se.cache.Size(); s > peak {
				peak = s
			}
			select {
			case <-done:
				return
			default:
				runtime.Gosched()
			}
		}
	}()
	restore()
	close(done)
	wg.Wait()
	after = se.cache.Size()
	if after > peak {
		peak = after
	}
	return peak, after
}

// TestBatchRestore_KeepsNoObjectItRead pins #2008. Every one-call restore
// (restore, download, browse, restore jobs download) made its extractor with
// a cache of 10 GB, and the whole-object read path cached each object of 64
// MiB or less it read. One call reads each object once, so nothing was ever
// served from it: a restore held every chunk or direct object it had read
// until it ended, memory that grew with the restore. On a NAS of 2 to 4 GB
// restoring a photo library, whose chunks are uncompressed and unframed, that
// is an out-of-memory kill partway through. An extractor made with 0 now keeps
// none, so a restore holds only what its groups in flight are reading: at most
// 16 groups, each holding about twice one object of 64 MiB or less. That bound
// can still exceed a 2 GB host; #2024 caps it.
func TestBatchRestore_KeepsNoObjectItRead(t *testing.T) {
	const objects = 40
	for _, shape := range []string{"tar", "zstd", "direct"} {
		t.Run(shape, func(t *testing.T) {
			m, store, targets, total := wholeObjects2008(t, shape, objects)
			se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").SetPrefix("p")
			var stats *RestoreStats
			var err error
			peak, after := peakCached(se, func() {
				stats, err = se.BatchRestore(context.Background(), targets, t.TempDir())
			})
			require.NoError(t, err)
			require.Zero(t, stats.Failed, "%v", stats.Errors)
			require.Equal(t, int64(len(targets)), stats.Restored)
			want := objects
			if shape == "direct" {
				want = len(targets)
			}
			assert.Equal(t, int64(want), stats.ChunksDownloaded, "each object is read once")
			assert.Zero(t, peak, "the restore kept up to %d bytes of the %d it read, for no later read", peak, total)
			assert.Zero(t, after, "the restore left %d bytes cached", after)
		})
	}
}
