package pipeline

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// windowsWritableFile writes a plain, writable file, which Go on Windows
// reports as mode 0666: Windows has no Unix permission bits.
func windowsWritableFile(t *testing.T) (dir, path string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("the 0666 a writable file reports is Windows-only")
	}
	dir = t.TempDir()
	path = filepath.Join(dir, "plain.txt")
	require.NoError(t, os.WriteFile(path, []byte("cargoship-test windows mode\n"), 0o600))
	return dir, path
}

// TestWindowsUpload_ChunkedModeIsNotWorldWritable pins #1439 for the chunked
// path: the tar header of a file archived on Windows recorded the 0666 Go
// reports there, and a restore on Unix applied it, leaving the file
// world-writable.
func TestWindowsUpload_ChunkedModeIsNotWorldWritable(t *testing.T) {
	dir, path := windowsWritableFile(t)
	info, err := os.Stat(path)
	require.NoError(t, err)

	stage, err := NewArchiverStage(&ArchiverConfig{Workers: 1, SourcePath: dir}, make(chan *Job), make(chan *Job))
	require.NoError(t, err)
	defer func() { _ = stage.Stop() }()
	var buf bytes.Buffer
	cwU := &countingWriter{w: &buf}
	tw := tar.NewWriter(cwU)
	files := []chunking.File{{Path: path, Size: info.Size(), ModTime: info.ModTime()}}
	job := &Job{Chunk: chunking.Chunk{Files: files}, Metadata: map[string]string{}}
	var total int64
	require.NoError(t, stage.addFilesWithParallelIO(context.Background(), tw, &framer{tw: tw, cwU: cwU}, job, files, &total))
	require.NoError(t, tw.Close())

	tr := tar.NewReader(&buf)
	hdr, err := tr.Next()
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, tr)
	assert.Zero(t, hdr.Mode&0o022, "the tar header records mode %o: restored on Unix, the file is group/world-writable", hdr.Mode)
	assert.Equal(t, int64(0o644), hdr.Mode&0o777)
}

// TestWindowsUpload_DirectModeIsNotWorldWritable is #1439 for direct mode,
// whose manifest entry records the mode instead of a tar header.
func TestWindowsUpload_DirectModeIsNotWorldWritable(t *testing.T) {
	dir, path := windowsWritableFile(t)
	b := &sentBytesBuilder{}
	require.NoError(t, runDirectUpload(t, &changingS3Client{}, b, dir, chunking.File{Path: path, Size: 28}))
	assert.Zero(t, b.mode&0o022, "the manifest records mode %o: restored on Unix, the file is group/world-writable", b.mode)
	assert.Equal(t, uint32(0o644), b.mode&0o777)
}
