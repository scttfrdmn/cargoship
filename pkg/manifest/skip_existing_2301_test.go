package manifest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// skipCases2301 are what can be at data/a.txt, the path of a file a
// --skip-existing restore of blocked2193 is asked for, that isn't a regular
// file, each with the clause the restore refuses it with. Each was kept as
// the file (#2301): the restore counted it "Kept (existing)", left its chunk
// out of a Glacier retrieval (SkippedTargets, #2234), and exited 0 with no
// copy of the file at all.
var skipCases2301 = []struct {
	name   string
	setup  func(t *testing.T, dest string)
	clause string
}{
	{"a directory", func(t *testing.T, dest string) {
		require.NoError(t, os.MkdirAll(filepath.Join(dest, "data", "a.txt"), 0o700))
	}, "refusing to restore data/a.txt: destination path is a directory"},
	{"a dangling symlink", func(t *testing.T, dest string) {
		require.NoError(t, os.Mkdir(filepath.Join(dest, "data"), 0o700))
		symlinkOrSkip(t, "nowhere", filepath.Join(dest, "data", "a.txt"))
	}, "refusing to restore data/a.txt: destination path is a symlink"},
	{"a symlink to a regular file", func(t *testing.T, dest string) {
		require.NoError(t, os.Mkdir(filepath.Join(dest, "data"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dest, "data", "other.txt"), []byte("other"), 0o600))
		symlinkOrSkip(t, "other.txt", filepath.Join(dest, "data", "a.txt"))
	}, "refusing to restore data/a.txt: destination path is a symlink"},
	{"a FIFO", func(t *testing.T, dest string) {
		require.NoError(t, os.Mkdir(filepath.Join(dest, "data"), 0o700))
		if err := mkfifoIfSupported(filepath.Join(dest, "data", "a.txt")); err != nil {
			t.Skipf("no FIFO here: %v", err)
		}
	}, "refusing to restore data/a.txt: destination path is not a regular file"},
}

// TestSkipExisting_RefusesWhatIsNotARegularFile pins #2301: under
// --skip-existing only a regular file at a file's path is kept. A directory,
// a symlink (dangling or not) or another non-regular file there isn't the
// file, so it is refused, as --overwrite refuses a write over a symlink or a
// directory (#2193): the pre-flight names it (UnwritableTargets), so a
// Glacier restore requests no retrieval for it, SkippedTargets doesn't claim
// it, and the restore fails it before fetching anything for it, leaving
// what is there as it was. The other file of its chunk is restored.
func TestSkipExisting_RefusesWhatIsNotARegularFile(t *testing.T) {
	for _, tc := range skipCases2301 {
		t.Run(tc.name, func(t *testing.T) {
			m, client, targets := blocked2193(t)
			dest := t.TempDir()
			tc.setup(t, dest)
			leaf := filepath.Join(dest, "data", "a.txt")
			before, err := os.Lstat(leaf)
			require.NoError(t, err)

			se := NewSelectiveExtractor(m, client, 0).SetExisting(ExistingSkip)
			assert.Empty(t, se.SkippedTargets(targets, dest), "what is at data/a.txt isn't kept as the file")
			refused := se.UnwritableTargets(targets, dest)
			if assert.Len(t, refused, 1, "the pre-flight refuses it: %v", refused) {
				assert.Equal(t, targets[0], refused[0].Target)
				assert.Equal(t, targets[0]+": "+tc.clause, refused[0].Err.Error())
			}

			stats, err := se.BatchRestore(restoreCtx(t), targets, dest)
			require.NoError(t, err)
			assert.Equal(t, int64(1), stats.Restored, "data/b.txt is restored")
			assert.Equal(t, int64(0), stats.Skipped, "nothing is kept")
			assert.Equal(t, int64(1), stats.Failed, "data/a.txt fails")
			assert.Contains(t, stats.Errors, targets[0]+": "+tc.clause)

			after, err := os.Lstat(leaf)
			require.NoError(t, err)
			assert.Equal(t, before.Mode().Type(), after.Mode().Type(), "what is at data/a.txt is left as it was")
			fi, err := os.Lstat(filepath.Join(dest, "data", "b.txt"))
			require.NoError(t, err)
			assert.True(t, fi.Mode().IsRegular())
			assert.Equal(t, int64(64), fi.Size())
		})
	}
}

// TestSkipExisting_KeepsARegularFile: a regular file at a file's path is
// still kept under --skip-existing, untouched, and claimed by SkippedTargets.
func TestSkipExisting_KeepsARegularFile(t *testing.T) {
	m, client, targets := blocked2193(t)
	dest := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dest, "data"), 0o700))
	leaf := filepath.Join(dest, "data", "a.txt")
	require.NoError(t, os.WriteFile(leaf, []byte("mine"), 0o600))

	se := NewSelectiveExtractor(m, client, 0).SetExisting(ExistingSkip)
	assert.Equal(t, []string{targets[0]}, se.SkippedTargets(targets, dest))
	assert.Empty(t, se.UnwritableTargets(targets, dest))

	stats, err := se.BatchRestore(restoreCtx(t), targets, dest)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Restored)
	assert.Equal(t, int64(1), stats.Skipped)
	assert.Equal(t, int64(0), stats.Failed, "errors: %v", stats.Errors)
	got, err := os.ReadFile(leaf)
	require.NoError(t, err)
	assert.Equal(t, "mine", string(got), "the file kept is left as it was")
}
