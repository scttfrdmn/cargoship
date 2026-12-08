package manifest

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tarChunkStore serves uncompressed, unframed chunks, as an upload of
// already-compressed files (photos, video) stores them, each holding one
// file. Every file holds the same bytes, which the store keeps once and
// serves each chunk's tar from as it is read, so a test of many large
// chunks holds one file's bytes, not one for each chunk. It reports each
// object's size, as S3 does.
type tarChunkStore struct {
	data    []byte
	heads   map[string][]byte // each chunk's tar header, by key
	trailer []byte
}

// GetObject serves the chunk at the input's key.
func (s *tarChunkStore) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	head, ok := s.heads[*in.Key]
	if !ok {
		return nil, fmt.Errorf("key not found: %s", *in.Key)
	}
	size := int64(len(head) + len(s.data) + len(s.trailer))
	return &s3.GetObjectOutput{ContentLength: &size,
		Body: io.NopCloser(io.MultiReader(bytes.NewReader(head), bytes.NewReader(s.data), bytes.NewReader(s.trailer)))}, nil
}

// tarChunks2024 builds a manifest of n chunks of one file of size bytes (a
// multiple of 512) each, and the store that serves them.
func tarChunks2024(t *testing.T, n int, size int64) (*Manifest, *tarChunkStore, []string) {
	t.Helper()
	data := bytes.Repeat([]byte("cargoship-2024 a large photo|"), int(size/29)+1)[:size]
	sum := sha256.Sum256(data)
	store := &tarChunkStore{data: data, heads: map[string][]byte{}, trailer: make([]byte, 1024)}
	m := &Manifest{Version: ManifestVersion, UploadID: "u-2024", Bucket: "test-bucket", Prefix: "p",
		ChecksumAlgorithm: ChecksumAlgorithmSHA256}
	var targets []string
	for i := 0; i < n; i++ {
		f := FileEntry{Path: fmt.Sprintf("/src/d%03d/photo.raw", i), Size: size, ModTime: time.Now(),
			Checksum: hex.EncodeToString(sum[:]), ChunkID: i, S3Key: fmt.Sprintf("uploads/u-2024/shard-0/chunk-%d.tar", i)}
		var head bytes.Buffer
		require.NoError(t, tar.NewWriter(&head).WriteHeader(&tar.Header{Name: f.Path, Size: size, Mode: 0o644}))
		store.heads["p/"+f.S3Key] = head.Bytes()
		m.Files = append(m.Files, f)
		m.Chunks = append(m.Chunks, ChunkEntry{ID: i, S3Key: f.S3Key, FileCount: 1, FilePaths: []string{f.Path},
			CompressedSize: int64(head.Len()) + size + 1024})
		targets = append(targets, f.Path)
	}
	m.TotalFiles, m.TotalChunks = int64(len(m.Files)), len(m.Chunks)
	return m, store, targets
}

// heapPeak runs restore while it samples the heap's live and unswept
// objects, with the GC run often so they are mostly live, and returns the
// most it saw above what the heap held before.
func heapPeak(restore func()) uint64 {
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	read := func() uint64 { metrics.Read(sample); return sample[0].Value.Uint64() }
	runtime.GC()
	base := read()
	var peak uint64
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			if h := read(); h > peak {
				peak = h
			}
			select {
			case <-done:
				return
			case <-tick.C:
			}
		}
	}()
	restore()
	close(done)
	wg.Wait()
	if peak < base {
		return 0
	}
	return peak - base
}

// TestBatchRestore_ManyLargeChunksStayUnderTheBufferCap pins #2024. Each of
// a restore's 16 groups read its object of 64 MiB or less whole, with
// io.ReadAll, whose growing buffer held about twice the object. A restore of
// large unframed chunks, as an upload over 10 GB writes them (64 MiB), held
// 16 of them at once: 2 GiB at 64 MiB, which a 2 GB host doesn't have. A
// group now reads into one buffer of the object's reported size, and one
// whose object would take the restore past maxBufferedBytes (256 MiB)
// streams it instead.
//
// A restore of 20 chunks of 60 MiB at 16 groups restores every file, and its
// heap stays under twice the cap. The heap holds the cap's four buffers, and
// also buffers a group has let go that the collector hasn't reclaimed yet:
// one still reachable when a concurrent mark began stays until the next
// cycle. Measured with GOGC at 10, the peak was 240.6 to 361.0 MiB in 45
// runs, at 1, 2 and 14 CPUs and under -race: four to six buffers. Before the
// fix it was 1657.3 and 1710.1 MiB at #2021's 4e07acbb, and 1767.8 and
// 1835.0 MiB at 36da2979, whose extractor still cached. The exact cap is
// TestBatchRestore_BufferedBytesStayUnderTheCap's, on the bytes reserved. It
// reads and writes 1.2 GB, so -short skips it.
func TestBatchRestore_ManyLargeChunksStayUnderTheBufferCap(t *testing.T) {
	if testing.Short() {
		t.Skip("restores 1.2 GB")
	}
	const chunks, size = 20, 60 << 20
	m, store, targets := tarChunks2024(t, chunks, size)
	se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").SetPrefix("p")
	require.Equal(t, DefaultRestoreConcurrency, se.poolSize())
	var stats *RestoreStats
	var err error
	peak := heapPeak(func() { stats, err = se.BatchRestore(context.Background(), targets, t.TempDir()) })
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	assert.Equal(t, int64(chunks), stats.Restored)
	assert.Equal(t, int64(chunks), stats.ChunksDownloaded)
	// Twice maxBufferedBytes, written as what it is, so the test builds where
	// the cap doesn't exist.
	const limit = 2 * 4 * maxBufferedObject
	t.Logf("peak heap above the start: %.1f MiB, at %d groups of %d chunks of %d MiB (limit %d MiB)",
		float64(peak)/(1<<20), se.poolSize(), chunks, size>>20, limit>>20)
	assert.Less(t, peak, uint64(limit), "the restore held %.1f MiB at once", float64(peak)/(1<<20))
}
