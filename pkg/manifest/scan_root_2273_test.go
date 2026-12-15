package manifest

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/sourcefs"
)

// TestScanLocalTreeAt_ReadsTheRootItWasGiven is #2273: a scan of a root
// opened before a directory on its path, or the root itself, was swapped for
// a link to another tree reads the tree the root was opened on. A scan by
// the path read the other tree: its files, and their sizes.
func TestScanLocalTreeAt_ReadsTheRootItWasGiven(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rel, link string // the directory swapped, and the one its link points to, below base
	}{
		{"a directory above the root", "share", "other"},
		{"the root itself", filepath.Join("share", "docs"), filepath.Join("other", "docs")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			if err := os.Symlink(base, filepath.Join(base, "probe")); err != nil {
				t.Skipf("can't make a symbolic link here: %v", err)
			}
			for rel, body := range map[string]string{
				"share/docs/mine.txt":     "mine",
				"share/docs/sub/deep.txt": "deep",
				"other/docs/mine.txt":     "cargoship-test 2273: not the root's",
				"other/docs/theirs.txt":   "cargoship-test 2273: not the root's",
			} {
				p := filepath.Join(base, filepath.FromSlash(rel))
				require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
				require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
			}
			docs := filepath.Join(base, "share", "docs")
			root := sourcefs.Open(docs)
			t.Cleanup(func() { assert.NoError(t, root.Close()) })

			swapped := filepath.Join(base, tc.rel)
			if err := os.Rename(swapped, swapped+".old"); err != nil {
				if runtime.GOOS == "windows" && errors.Is(err, fs.ErrPermission) {
					t.Skipf("Windows refused to rename %s, which a handle is open in: %v", swapped, err)
				}
				require.NoError(t, err)
			}
			require.NoError(t, os.Symlink(filepath.Join(base, tc.link), swapped))

			tree, err := ScanLocalTreeAt(root, nil)
			require.NoError(t, err)
			assert.Equal(t, docs, tree.Root, "the tree is named by the root's path")
			got := map[string]int64{}
			for _, f := range tree.Files {
				got[filepath.ToSlash(f.Path)] = f.Size
			}
			assert.Equal(t, map[string]int64{"mine.txt": 4, "sub/deep.txt": 4}, got,
				"the scan reads the tree the root was opened on, and none of the other")
			assert.Empty(t, tree.SkippedPaths)

			byPath, err := ScanLocalTree(docs, nil)
			if tc.rel == "share" {
				require.NoError(t, err)
				assert.Len(t, byPath.Files, 2, "a scan by the path reads the other tree")
				assert.Contains(t, filepath.ToSlash(byPath.Files[1].Path), "theirs.txt")
			}
		})
	}
}

// TestScanLocalTreeAt_ARelativeRoot: a root opened at a relative path names
// the tree and its files below its absolute path, as ScanLocalTree does.
func TestScanLocalTreeAt_ARelativeRoot(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "src", "a"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "src", "a", "f.txt"), []byte("f"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "src", "skip.log"), []byte("log"), 0o600))
	t.Chdir(dir)

	root := sourcefs.Open("src")
	t.Cleanup(func() { assert.NoError(t, root.Close()) })
	tree, err := ScanLocalTreeAt(root, []string{"*.log"})
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "src"), tree.Root)
	require.Len(t, tree.Files, 1)
	assert.Equal(t, filepath.Join("a", "f.txt"), tree.Files[0].Path)
}
