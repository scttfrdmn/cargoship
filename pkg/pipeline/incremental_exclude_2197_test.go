package pipeline

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestFilterFiles_Excludes pins #2197: the walk an incremental plan makes
// leaves out what the upload's exclude patterns match, by the uploader's rule
// (manifest.MatchesExcludePattern), as the sync's own scan does. A resume of
// a `sync --exclude` plans with it, and counted the files the sync excludes
// as new ones, read the directories it excludes, and failed on one it
// couldn't read.
func TestFilterFiles_Excludes(t *testing.T) {
	src := t.TempDir()
	for _, rel := range []string{"a.txt", "run.log", "sub/b.txt", "sub/c.log", "#recycle/old.txt", "keep/x/y.txt",
		"keep/x/skip/z.txt"} {
		p := filepath.Join(src, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
		require.NoError(t, os.WriteFile(p, []byte(rel), 0o600))
	}
	scan := func(t *testing.T, excludes []string) ([]string, IncrementalStats, error) {
		t.Helper()
		sc, err := NewIncrementalScanner(&manifest.Manifest{}, "")
		require.NoError(t, err)
		sc.Exclude(excludes)
		files, err := sc.FilterFiles(src)
		return files, sc.Stats(), err
	}

	files, stats, err := scan(t, nil)
	require.NoError(t, err)
	assert.Len(t, files, 7, "no patterns, no file left out")
	assert.Equal(t, int64(7), stats.FilesScanned)

	files, stats, err = scan(t, []string{"*.log", "#recycle/", "keep/x/skip", ""})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"a.txt", filepath.FromSlash("sub/b.txt"), filepath.FromSlash("keep/x/y.txt")}, files)
	assert.Equal(t, int64(3), stats.FilesScanned, "an excluded file isn't counted as scanned")

	files, _, err = scan(t, []string{"*"})
	require.NoError(t, err)
	assert.Empty(t, files, "a pattern that matches every entry leaves out every one, but not the root")

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return // a mode doesn't keep the owner, or root, out
	}
	locked := filepath.Join(src, "#recycle")
	require.NoError(t, os.Chmod(locked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	files, _, err = scan(t, []string{"#recycle"})
	require.NoError(t, err, "a directory the patterns exclude isn't read, so one that can't be read doesn't fail the walk")
	assert.Len(t, files, 6)
	_, _, err = scan(t, nil)
	assert.Error(t, err, "one that isn't excluded still does")
}
