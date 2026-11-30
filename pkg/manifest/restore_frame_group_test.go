package manifest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tallyRanges serves one object, honoring Range like S3, and totals the
// requests and bytes it served. Safe for concurrent use.
type tallyRanges struct {
	object []byte
	mu     sync.Mutex
	calls  int
	served int64
}

func (d *tallyRanges) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	body := d.object
	var cr *string
	if in.Range != nil {
		var start, end int64
		if _, err := fmt.Sscanf(*in.Range, "bytes=%d-%d", &start, &end); err != nil {
			return nil, err
		}
		if start < 0 || end >= int64(len(d.object)) || start > end {
			return nil, fmt.Errorf("range %q out of bounds", *in.Range)
		}
		body = d.object[start : end+1]
		s := fmt.Sprintf("bytes %d-%d/%d", start, end, len(d.object))
		cr = &s
	}
	d.mu.Lock()
	d.calls++
	d.served += int64(len(body))
	d.mu.Unlock()
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(body)), ContentRange: cr}, nil
}

// TestBatchRestore_FetchesEachFrameOnce pins #1036: the frame path ran per
// file, so N small files sharing a frame fetched (and decoded) that frame N
// times. The audit measured 1500 8 KiB files fetching 10.2 GB for 12 MB, about
// 834 times the data, in egress, Glacier retrieval and time. Files are now
// grouped by frame, and each frame is fetched once for all of its files.
func TestBatchRestore_FetchesEachFrameOnce(t *testing.T) {
	const n = 120
	files := make([]framedFile, n)
	targets := make([]string, n)
	for i := range files {
		files[i] = framedFile{
			name:    fmt.Sprintf("small/f-%03d.txt", i),
			content: bytes.Repeat([]byte(fmt.Sprintf("cargoship-frame-group-%03d|", i)), 40),
		}
		targets[i] = files[i].name
	}
	key := "backups/uploads/20261130-frames/shard-0/chunk-0.tar.zst"
	obj, frames, offsets := buildStdlibFramedChunk(t, files, 32<<10)
	require.Greater(t, len(frames), 1, "the chunk must have several frames")
	require.Less(t, len(frames), n/10, "each frame must hold many files")
	m := framedManifest(key, files, frames, offsets)
	m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
	for i := range m.Files {
		m.Files[i].Checksum = sha256hexIndep(files[i].content)
	}

	store := &tallyRanges{object: obj}
	se := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket")
	dest := t.TempDir()
	stats, err := se.BatchRestore(context.Background(), targets, dest)
	require.NoError(t, err)
	require.Zero(t, stats.Failed, "%v", stats.Errors)
	assert.Equal(t, int64(n), stats.Restored)

	assert.Equal(t, len(frames), store.calls, "one request per frame, not one per file")
	assert.LessOrEqual(t, store.served, int64(len(obj)), "restoring every file must not fetch more than the chunk")
	assert.Equal(t, int64(len(frames)), stats.ChunksDownloaded)

	for _, f := range files {
		got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(f.name)))
		require.NoError(t, err)
		require.Equal(t, f.content, got, "%s", f.name)
	}
}

// TestBatchRestore_FrameGroupFailsEveryFile: when a shared frame can't be used
// (here its bytes fail the frame checksum), every requested file in it fails,
// and none is written.
func TestBatchRestore_FrameGroupFailsEveryFile(t *testing.T) {
	files := []framedFile{
		{"g/a", bytes.Repeat([]byte("cargoship-frame-a|"), 50)},
		{"g/b", bytes.Repeat([]byte("cargoship-frame-b|"), 50)},
		{"g/c", bytes.Repeat([]byte("cargoship-frame-c|"), 50)},
	}
	key := "backups/uploads/20261130-frames/shard-0/chunk-0.tar.zst"
	obj, frames, offsets := buildStdlibFramedChunk(t, files, 1<<20)
	require.Len(t, frames, 1)
	m := framedManifest(key, files, frames, offsets)
	tampered := append([]byte(nil), obj...)
	tampered[len(tampered)-1] ^= 0xFF

	store := &tallyRanges{object: tampered}
	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").
		BatchRestore(context.Background(), []string{"g/a", "g/b", "g/c"}, dest)
	require.NoError(t, err)
	assert.Zero(t, stats.Restored)
	assert.Equal(t, int64(3), stats.Failed)
	assert.Equal(t, 1, store.calls, "the frame is fetched once")
	assert.True(t, hasReason(stats, "frame checksum mismatch"), "reasons: %v", stats.Errors)
	for _, f := range files {
		_, statErr := os.Stat(filepath.Join(dest, filepath.FromSlash(f.name)))
		assert.True(t, os.IsNotExist(statErr), "%s must not be written", f.name)
	}
}
