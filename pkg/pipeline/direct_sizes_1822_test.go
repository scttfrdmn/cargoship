package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// sizesBuilder1822 records the size the direct uploader tells the manifest
// for each file.
type sizesBuilder1822 struct {
	sentBytesBuilder
	mu    sync.Mutex
	sizes map[string]int64
}

func (b *sizesBuilder1822) RecordDirect(path string, r manifest.DirectFileRecord) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sizes[path] = r.Size
}

// TestDirectUpload_CountsTheBytesItSent pins #1822 review round 1 (I1). A
// file uploaded as its own object is sent at its size when it is read, and
// the manifest records that size (#1015), but the budget ledger (addStored)
// and the job's bytes, which become Result.TotalBytes, kept the scan's size,
// and nothing warned of the change. Both now count the bytes sent, and each
// file whose size changed is warned of once, as an archived one is (#1820).
func TestDirectUpload_CountsTheBytesItSent(t *testing.T) {
	src := t.TempDir()
	scanTime := time.Unix(1_700_000_000, 0)
	var files []chunking.File
	for _, name := range []string{"grew.dat", "shrank.dat", "same.dat"} {
		p := filepath.Join(src, name)
		require.NoError(t, os.WriteFile(p, bytes.Repeat([]byte("s"), 4000), 0o600))
		files = append(files, chunking.File{Path: p, Size: 4000, ModTime: scanTime})
	}
	// After the scan: grew.dat grows and shrank.dat shrinks.
	require.NoError(t, os.WriteFile(files[0].Path, bytes.Repeat([]byte("G"), 1_051_576), 0o600))
	require.NoError(t, os.WriteFile(files[1].Path, []byte("cargoship-test 1822 short"), 0o600))
	sent := map[string]int64{files[0].Path: 1_051_576, files[1].Path: int64(len("cargoship-test 1822 short")), files[2].Path: 4000}
	var want int64
	for _, n := range sent {
		want += n
	}

	ctx := context.Background()
	in, out := make(chan *Job, 2), make(chan *Job, 2)
	b := &sizesBuilder1822{sizes: map[string]int64{}}
	up, err := NewDirectUploaderStage(&DirectUploaderConfig{
		S3Client: &changingS3Client{}, Bucket: "b", SourcePath: src, UploadID: "u", FileChecksums: true,
		ManifestBuilder: b, Workers: 1, MaxRetries: 3, RetryDelay: time.Millisecond,
		WorkerPool: NewAdaptiveWorkerPool(ctx, &AdaptiveWorkerPoolConfig{InitialWorkers: 1, MaxWorkers: 1}),
	}, in, out)
	require.NoError(t, err)
	var job, again *Job
	said := captureStderr(t, func() {
		require.NoError(t, up.Start(ctx))
		in <- &Job{ID: 1, Chunk: chunking.Chunk{ID: 1, Files: files, TotalSize: 3 * 4000, FileCount: 3}}
		// Sent again in a run, a file isn't warned of again.
		in <- &Job{ID: 2, Chunk: chunking.Chunk{ID: 2, Files: files[:1], TotalSize: 4000, FileCount: 1}}
		close(in)
		job, again = <-out, <-out
		_ = up.Stop()
	})
	if job.ID != 1 {
		job, again = again, job
	}
	require.NoError(t, job.Error)
	require.NoError(t, again.Error)
	assert.Equal(t, int64(1_051_576), again.ArchiveSize.Load())

	assert.Equal(t, sent, b.sizes, "the manifest records the bytes sent (#1015)")
	assert.Equal(t, want, job.ArchiveSize.Load(), "Result.TotalBytes: the bytes sent, not the scan's %d", 3*4000)
	var ledger int64
	for _, c := range job.storedByClass {
		ledger += c.Bytes
	}
	assert.Equal(t, want, ledger, "the budget ledger counts the bytes sent")

	assert.Equal(t, 1, strings.Count(said, fmt.Sprintf("%q changed size during the upload (4000 bytes when scanned, 1051576 when read)",
		files[0].Path)), said)
	assert.Equal(t, 1, strings.Count(said, fmt.Sprintf("%q changed size during the upload (4000 bytes when scanned, %d when read)",
		files[1].Path, len("cargoship-test 1822 short"))), said)
	assert.Equal(t, 2, strings.Count(said, "changed size"), "only the files that changed: %s", said)
}
