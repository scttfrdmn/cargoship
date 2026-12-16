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

// TestProbeSourceFoldsCaseAt_ReadsTheRootItHolds is #2273's review, I2: a
// probe of a root held open lists and looks up names through its handle, so
// a directory above the root, or the root itself, swapped for a link to
// another tree changes nothing it reads. The root's names hold no letter, so
// it can't tell; the other tree's can, and a probe of the path reads them.
// The probe two directories down reads through handles opened below the
// root's.
func TestProbeSourceFoldsCaseAt_ReadsTheRootItHolds(t *testing.T) {
	want := foldsCaseOn(t, t.TempDir())
	for _, tc := range []struct{ swapped, link string }{
		{"share", "other"},
		{filepath.Join("share", "docs"), filepath.Join("other", "docs")},
	} {
		t.Run(tc.swapped, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			if err := os.Symlink(base, filepath.Join(base, "probe")); err != nil {
				t.Skipf("can't make a symbolic link here: %v", err)
			}
			require.NoError(t, os.Remove(filepath.Join(base, "probe")))
			for _, rel := range []string{"share/docs/123.456", "share/docs/2024/07/x.dat", "other/docs/letters.txt"} {
				p := filepath.Join(base, filepath.FromSlash(rel))
				require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
				require.NoError(t, os.WriteFile(p, nil, 0o600))
			}
			docs := filepath.Join(base, "share", "docs")
			deep := sourcefs.Open(filepath.Join(docs, "2024"))
			if got := ProbeSourceFoldsCaseAt(deep); assert.NotNil(t, got, "a name two directories down tells") {
				assert.Equal(t, want, *got)
			}
			require.NoError(t, deep.Close()) // so Windows lets it be removed
			require.NoError(t, os.RemoveAll(filepath.Join(docs, "2024")))
			root := sourcefs.Open(docs)
			t.Cleanup(func() { assert.NoError(t, root.Close()) })
			require.True(t, root.Held())

			from := filepath.Join(base, tc.swapped)
			if err := os.Rename(from, from+".old"); err != nil {
				if runtime.GOOS != "windows" || !errors.Is(err, fs.ErrPermission) {
					t.Fatalf("rename %s away: %v", from, err)
				}
				t.Skipf("Windows refused to rename %s, which a handle is open in: %v", from, err)
			}
			t.Cleanup(func() {
				assert.NoError(t, os.Remove(from))
				assert.NoError(t, os.Rename(from+".old", from))
			})
			require.NoError(t, os.Symlink(filepath.Join(base, tc.link), from))

			require.NotNil(t, ProbeSourceFoldsCase(docs), "the path names the other tree, whose names tell")
			assert.Nil(t, ProbeSourceFoldsCaseAt(root), "the root held open holds no name that tells")
		})
	}
	t.Run("a root that is no directory held open", func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "Letters.txt")
		require.NoError(t, os.WriteFile(file, nil, 0o600))
		for _, path := range []string{file, filepath.Join(dir, "missing")} {
			root := sourcefs.Open(path)
			assert.Nil(t, ProbeSourceFoldsCaseAt(root), path)
			require.NoError(t, root.Close())
		}
	})
}
