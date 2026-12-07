package pipeline

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// TestArchive_CountsTheBytesItWrote pins #1820 for both archiver paths (fewer
// than 3 files streams each file; 3 or more are read in parallel). The
// archiver archives a file at its size when it reads it (#910), but counted
// each file at the scan's size, so the chunk's archive size, its manifest
// entry and its shard's stats kept the scan's sum. It now counts the bytes it
// wrote, records them on the job, and warns once of each file whose size
// changed.
func TestArchive_CountsTheBytesItWrote(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files int
	}{{"streaming path", 2}, {"parallel path", 4}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			scanTime := time.Unix(1_700_000_000, 0)
			var files []chunking.File
			for i := 0; i < tc.files; i++ {
				p := filepath.Join(dir, fmt.Sprintf("%c.dat", 'a'+i))
				require.NoError(t, os.WriteFile(p, bytes.Repeat([]byte{byte('a' + i)}, 1000), 0o600))
				files = append(files, chunking.File{Path: p, Size: 1000, ModTime: scanTime})
			}
			// After the scan: a.dat shrinks and b.dat grows.
			require.NoError(t, os.WriteFile(files[0].Path, []byte("cargoship-test 1820 short"), 0o600))
			require.NoError(t, os.WriteFile(files[1].Path, bytes.Repeat([]byte("G"), 1500), 0o600))
			want := int64(len("cargoship-test 1820 short") + 1500 + 1000*(tc.files-2))

			stage, err := NewArchiverStage(&ArchiverConfig{Workers: 1, SourcePath: dir}, make(chan *Job), make(chan *Job))
			require.NoError(t, err)
			defer func() { _ = stage.Stop() }()
			var buf bytes.Buffer
			cwU := &countingWriter{w: &buf}
			tw := tar.NewWriter(cwU)
			job := &Job{Chunk: chunking.Chunk{Files: files, TotalSize: int64(1000 * tc.files)}, Metadata: map[string]string{}}
			var total int64
			said := captureStderr(t, func() {
				require.NoError(t, stage.addFilesWithParallelIO(context.Background(), tw, &framer{tw: tw, cwU: cwU}, job, files, &total))
				// Archived again in a run, a file isn't warned of again.
				stage.warnChangedSize(files[1], 1500)
			})
			require.NoError(t, tw.Close())
			assert.Equal(t, want, total, "the bytes written, not the scan's %d", 1000*tc.files)

			assert.Equal(t, 1, strings.Count(said, fmt.Sprintf("%q changed size during the upload (1000 bytes when scanned, %d when read)",
				files[0].Path, len("cargoship-test 1820 short"))), said)
			assert.Equal(t, 1, strings.Count(said, fmt.Sprintf("%q changed size during the upload (1000 bytes when scanned, 1500 when read)",
				files[1].Path)), said)
			assert.Equal(t, 2, strings.Count(said, "changed size"), "only the files that changed: %s", said)
		})
	}
}

// TestJob_UncompressedSize pins what a chunk's manifest entry records as its
// uncompressed size (#1820): the bytes the archiver wrote, once it has
// written them, and the scan's sum for a job no archiver wrote.
func TestJob_UncompressedSize(t *testing.T) {
	job := &Job{Chunk: chunking.Chunk{TotalSize: 3000}}
	assert.Equal(t, int64(3000), job.uncompressedSize(), "not archived: the scan's sum")
	job.setArchivedBytes(2525)
	assert.Equal(t, int64(2525), job.uncompressedSize())
	job.setArchivedBytes(0)
	assert.Zero(t, job.uncompressedSize(), "files that were emptied hold no bytes")
}
