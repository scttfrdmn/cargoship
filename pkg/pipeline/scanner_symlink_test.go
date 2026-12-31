package pipeline

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// skipWithoutSymlinks skips a test on Windows, where creating a symlink needs a
// privilege the test runner may not have.
func skipWithoutSymlinks(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
}

// symlinkTree makes a source tree with files regular files (f00000.dat, ...)
// and links symlinks (l0.txt, ...) to a file outside the tree.
func symlinkTree(t *testing.T, links, files int) string {
	t.Helper()
	root := t.TempDir()
	target := filepath.Join(t.TempDir(), "target.txt")
	require.NoError(t, os.WriteFile(target, []byte("cargoship-test symlink target\n"), 0o600))
	if files > 0 {
		writePrefixedFiles(t, root, "f", files, 64)
	}
	for i := 0; i < links; i++ {
		require.NoError(t, os.Symlink(target, filepath.Join(root, fmt.Sprintf("l%d.txt", i))))
	}
	return root
}

// captureStderr runs fn with os.Stderr redirected and returns what it wrote. The
// scanner warns on os.Stderr, as the CLI's other warnings do.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	orig := os.Stderr
	os.Stderr = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() { os.Stderr = orig }()
	fn()
	os.Stderr = orig
	require.NoError(t, w.Close())
	out := <-done
	require.NoError(t, r.Close())
	return out
}

// scanTree runs the scanner over root and returns the base names it chunked and
// the scan's error. The stage is left in *stage, when given, for its counters.
func scanTree(t *testing.T, cfg *ScannerConfig, stage ...**ScannerStage) ([]string, error) {
	t.Helper()
	output := make(chan *Job, 10)
	s, err := NewScannerStage(cfg, output, nil)
	require.NoError(t, err)
	require.NoError(t, s.Start(context.Background()))
	var got []string
	for job := range output {
		for _, f := range job.Chunk.Files {
			got = append(got, filepath.Base(f.Path))
		}
	}
	require.NoError(t, s.Stop())
	if len(stage) > 0 {
		*stage[0] = s
	}
	return got, s.Error()
}

// TestScanner_SymlinkOnlyTreeHasNothingToUpload pins #1239. The scanner dropped
// every symlink without a word, so a tree of symlinks scanned as an empty
// success: the upload wrote a manifest with 0 files and exited 0. The scan now
// names each link and fails with a nothing-to-upload error.
func TestScanner_SymlinkOnlyTreeHasNothingToUpload(t *testing.T) {
	skipWithoutSymlinks(t)
	root := symlinkTree(t, 5, 0)
	var got []string
	var scanErr error
	var s *ScannerStage
	stderr := captureStderr(t, func() {
		got, scanErr = scanTree(t, &ScannerConfig{RootPath: root, Workers: 2}, &s)
	})
	assert.Empty(t, got)
	require.Error(t, scanErr, "a tree of symlinks only must not scan as an empty success")
	assert.Contains(t, scanErr.Error(), "nothing to upload: 5 symbolic links skipped")
	var nothing *manifest.NothingToUploadError
	require.ErrorAs(t, scanErr, &nothing)
	assert.Equal(t, int64(5), nothing.Symlinks)
	assert.Equal(t, int64(5), s.SkippedSymlinks())
	for i := 0; i < 5; i++ {
		assert.Contains(t, stderr, fmt.Sprintf("l%d.txt\": symbolic link (not followed)", i))
	}
}

// TestScanner_MixedTreeWarnsAboutEachSymlink: a symlink next to regular files
// is skipped with a warning naming it, as a FIFO is (#1010), and the files
// upload.
func TestScanner_MixedTreeWarnsAboutEachSymlink(t *testing.T) {
	skipWithoutSymlinks(t)
	root := symlinkTree(t, 1, 2)
	var got []string
	var scanErr error
	var s *ScannerStage
	stderr := captureStderr(t, func() {
		got, scanErr = scanTree(t, &ScannerConfig{RootPath: root, Workers: 2}, &s)
	})
	require.NoError(t, scanErr)
	assert.ElementsMatch(t, []string{"f00000.dat", "f00001.dat"}, got)
	assert.Equal(t, int64(1), s.SkippedSymlinks())
	assert.Contains(t, stderr, fmt.Sprintf("Skipping %q: symbolic link (not followed)", filepath.Join(root, "l0.txt")))
}

// TestScanner_ManySymlinksAreSummarised: past maxNamedNonRegular links the scan
// stops naming them and prints a count.
func TestScanner_ManySymlinksAreSummarised(t *testing.T) {
	skipWithoutSymlinks(t)
	root := symlinkTree(t, 25, 1)
	var scanErr error
	stderr := captureStderr(t, func() {
		_, scanErr = scanTree(t, &ScannerConfig{RootPath: root, Workers: 2})
	})
	require.NoError(t, scanErr)
	assert.Equal(t, 20, strings.Count(stderr, "symbolic link (not followed)"), stderr)
	assert.Contains(t, stderr, "Skipped 25 symbolic links in all")
}

// TestScanner_ExcludedSymlinkIsNotReported: an excluded entry is the operator's
// choice, so a symlink an exclusion matches is neither named nor counted.
func TestScanner_ExcludedSymlinkIsNotReported(t *testing.T) {
	skipWithoutSymlinks(t)
	root := symlinkTree(t, 1, 1)
	var got []string
	var scanErr error
	stderr := captureStderr(t, func() {
		got, scanErr = scanTree(t, &ScannerConfig{RootPath: root, Workers: 2, ExcludePatterns: []string{"l0.txt"}})
	})
	require.NoError(t, scanErr)
	assert.Equal(t, []string{"f00000.dat"}, got)
	assert.NotContains(t, stderr, "symbolic link")
}

// TestScanner_EmptyTreeIsNotAnError keeps an empty source what it was: a scan
// with nothing in it, not an error.
func TestScanner_EmptyTreeIsNotAnError(t *testing.T) {
	got, err := scanTree(t, &ScannerConfig{RootPath: t.TempDir(), Workers: 2})
	require.NoError(t, err)
	assert.Empty(t, got)
}

// TestEstimateWorkload_SkipsSymlinks: the estimate counts what the scanner
// stores. It counted symlinks, so "Files: 5" and the direct-mode line disagreed
// with a manifest of 4 (#1239).
func TestEstimateWorkload_SkipsSymlinks(t *testing.T) {
	skipWithoutSymlinks(t)
	root := symlinkTree(t, 1, 4)
	count, size, err := EstimateWorkload(context.Background(), root)
	require.NoError(t, err)
	assert.Equal(t, int64(4), count, "a symlink is not a file the upload stores")
	assert.Equal(t, int64(4*64), size)
}

// TestPipeline_SymlinkOnlyTreeFails: the run fails on a tree of symlinks rather
// than reporting a successful upload of nothing.
func TestPipeline_SymlinkOnlyTreeFails(t *testing.T) {
	skipWithoutSymlinks(t)
	root := symlinkTree(t, 3, 0)
	p, err := NewPipeline(&PipelineConfig{
		ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
		S3Bucket: "test-bucket", SourcePath: root,
	})
	require.NoError(t, err)
	var runErr error
	_ = captureStderr(t, func() { _, runErr = runClosed(context.Background(), p, root) })
	require.Error(t, runErr)
	assert.Contains(t, runErr.Error(), "nothing to upload: 3 symbolic links skipped")
}
