//go:build linux

package manifest

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDVCReadsLeaveAccessTimeAlone pins #1551 for `upload --dvc-stage` and
// --dvc-auto: they read dvc.yaml and dvc.lock, which are in the tree being
// uploaded, with os.ReadFile, so on Linux --dvc-stage, which reads them before
// the scan, made --auto-tier see both as just accessed, in that run and the
// next. Each file's access time is older than its modification time, so
// relatime (the usual default) updates it on a plain read.
func TestDVCReadsLeaveAccessTimeAlone(t *testing.T) {
	dir := t.TempDir()
	copyFixtures(t, dir)
	yamlPath, lockPath := filepath.Join(dir, "dvc.yaml"), filepath.Join(dir, "dvc.lock")
	old := time.Now().Add(-400 * 24 * time.Hour).Truncate(time.Second)
	reset := func() {
		t.Helper()
		for _, p := range []string{yamlPath, lockPath} {
			require.NoError(t, os.Chtimes(p, old, old.Add(time.Hour)))
		}
	}
	unchanged := func(name string, paths ...string) {
		t.Helper()
		for _, p := range paths {
			assert.True(t, fileAccessTime(t, p).Equal(old), "%s updated %s's access time: %s, was %s",
				name, filepath.Base(p), fileAccessTime(t, p), old)
		}
	}

	reset()
	f, err := os.Open(yamlPath)
	require.NoError(t, err)
	_, err = io.ReadAll(f)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	if fileAccessTime(t, yamlPath).Equal(old) {
		t.Skip("this mount doesn't update access times on read (noatime?), so it can't show O_NOATIME's effect")
	}

	reset()
	p, err := ExtractDVCPipeline(dir, "preprocess")
	require.NoError(t, err)
	require.NotEmpty(t, p.Command, "dvc.yaml was read")
	require.NotEmpty(t, p.LockHash, "dvc.lock was read")
	unchanged("ExtractDVCPipeline", yamlPath, lockPath)

	reset()
	index, err := BuildFileStageIndex(dir)
	require.NoError(t, err)
	require.NotEmpty(t, index, "dvc.yaml was read")
	unchanged("BuildFileStageIndex", yamlPath)
}
