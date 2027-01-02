//go:build unix

package manifest

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestComputeDelta_ATrackedFileThatIsNowNotRegular pins #1864. A file the
// previous version records that is now a symbolic link, a FIFO or another
// special file isn't stored, so `sync --track-deletes` recorded it deleted,
// and the dataset no longer restored it, while `upload --incremental` keeps
// the previous version's copy (#1818). The delta now reports it as
// NotRegular, with the previous version's entry, and never as Deleted, with
// delete tracking or without. A file that is gone is still Deleted, and a new
// link is no change.
func TestComputeDelta_ATrackedFileThatIsNowNotRegular(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(root, rel), []byte(body), 0o600))
	}
	write("a.txt", "cargoship-test 1864 a\n")
	write("b.txt", "cargoship-test 1864 b\n")
	write("c.txt", "cargoship-test 1864 c\n")
	write("d.txt", "cargoship-test 1864 d\n")
	tree, err := ScanLocalTree(root, nil)
	require.NoError(t, err)
	prev := &Manifest{UploadID: "v1", SourcePath: root}
	for _, f := range tree.Files {
		prev.Files = append(prev.Files, FileEntry{Path: filepath.Join(root, f.Path), Size: f.Size, ModTime: f.ModTime,
			S3Key: "uploads/v1/" + f.Path, ObjectETag: "e", Mode: new(uint32(0o644))})
	}

	require.NoError(t, os.Remove(filepath.Join(root, "b.txt")))
	require.NoError(t, os.Symlink("a.txt", filepath.Join(root, "b.txt")))
	require.NoError(t, os.Remove(filepath.Join(root, "c.txt")))
	require.NoError(t, syscall.Mkfifo(filepath.Join(root, "c.txt"), 0o600))
	require.NoError(t, os.Remove(filepath.Join(root, "d.txt")))
	require.NoError(t, os.Symlink("a.txt", filepath.Join(root, "new.lnk")))
	tree, err = ScanLocalTree(root, nil)
	require.NoError(t, err)

	for _, track := range []bool{true, false} {
		t.Run(fmt.Sprintf("track deletes %v", track), func(t *testing.T) {
			delta, err := ComputeDelta(tree.Files, prev, &SyncOptions{TrackDeletes: track, SkippedPaths: tree.SkippedPaths})
			require.NoError(t, err)
			if track {
				assert.Equal(t, []string{filepath.Join(root, "d.txt")}, delta.Deleted, "only the file that is gone")
			} else {
				assert.Empty(t, delta.Deleted)
			}
			assert.Empty(t, delta.New, "a new link is no change")
			assert.Empty(t, delta.Modified)
			assert.Equal(t, []NotRegularPath{{At: "b.txt", Type: fs.ModeSymlink, Files: 1},
				{At: "c.txt", Type: fs.ModeNamedPipe, Files: 1}}, delta.NotRegular)
			b, c := tree.Abs("b.txt"), tree.Abs("c.txt")
			assert.Equal(t, filepath.Join(root, "b.txt"), b)
			assert.Equal(t, fmt.Sprintf("⚠️  %q is now a symbolic link: not stored; the previous version's copy stands\n",
				b), delta.NotRegular[0].Note(b), "as upload --incremental words it (#1818)")
			assert.Equal(t, fmt.Sprintf("⚠️  %q is now not a regular file (%s): not stored; the previous version's "+
				"copy stands\n", c, fs.ModeNamedPipe), delta.NotRegular[1].Note(c))
		})
	}

	t.Run("without the scan's skipped paths", func(t *testing.T) {
		delta, err := ComputeDelta(tree.Files, prev, &SyncOptions{TrackDeletes: true})
		require.NoError(t, err)
		assert.Len(t, delta.Deleted, 3, "a caller that names no skipped path gets the delta it got before")
		assert.Empty(t, delta.NotRegular)
	})
}

// TestScanLocalTree_RecordsEverySkippedPath pins that the scan keeps every
// entry it skipped by its path, past the MaxNamedSkipped it names, so the
// delta judges each one (#1864). The root itself, a link the scan doesn't
// follow, is not under itself.
func TestScanLocalTree_RecordsEverySkippedPath(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "a.txt"), []byte("cargoship-test 1864\n"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o700))
	n := MaxNamedSkipped + 5
	for i := range n {
		require.NoError(t, os.Symlink("../a.txt", filepath.Join(root, "sub", fmt.Sprintf("l%02d", i))))
	}
	tree, err := ScanLocalTree(root, nil)
	require.NoError(t, err)
	assert.Len(t, tree.Skipped, MaxNamedSkipped)
	require.Len(t, tree.SkippedPaths, n)
	mode, ok := tree.SkippedPaths["sub/l24"]
	require.True(t, ok, "keyed by the slash-separated path under the root")
	assert.Equal(t, fs.ModeSymlink, mode)
	assert.Equal(t, filepath.Join(root, "sub", "l24"), tree.Abs("sub/l24"), "as the walk found it")
	assert.Equal(t, tree.Skipped[0].Path, tree.Abs("sub/l00"))

	link := filepath.Join(t.TempDir(), "root")
	require.NoError(t, os.Symlink(root, link))
	tree, err = ScanLocalTree(link, nil)
	require.NoError(t, err)
	assert.Empty(t, tree.SkippedPaths, "the root is no path under itself")
}
