package manifest

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// assertRenameNoReplace checks renameNoReplace in a new root (#2615): it
// refuses to replace a file, in the directory or from another, leaving both
// as they were, and renames to a free name, in the directory or into
// another. Where the root ignores case, it refuses a name that differs from
// the file there only in case.
func assertRenameNoReplace(t *testing.T, p *publishes) {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	require.NoError(t, root.Mkdir("sub", 0o755))
	write := func(name, content string) {
		t.Helper()
		require.NoError(t, root.WriteFile(name, []byte(content), 0o644))
	}
	read := func(name string) string {
		t.Helper()
		b, err := root.ReadFile(name)
		require.NoError(t, err)
		return string(b)
	}

	for _, tc := range []struct{ name, from, to string }{
		{"in its directory", "sub/.cargoship-restore-1.tmp", "sub/x.txt"},
		{"from another directory", ".cargoship-restore-2.tmp", "sub/x.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write("sub/x.txt", "there\n")
			write(tc.from, "restored\n")
			err := renameNoReplace(root, p, device{}, tc.from, tc.to)
			require.Error(t, err)
			assert.ErrorIs(t, err, fs.ErrExist)
			assert.Equal(t, "there\n", read(tc.to), "what is there is left")
			assert.Equal(t, "restored\n", read(tc.from), "and so is the file")

			free := path.Join(path.Dir(tc.to), "y.txt")
			require.NoError(t, renameNoReplace(root, p, device{}, tc.from, free))
			assert.Equal(t, "restored\n", read(free))
			_, err = root.Lstat(tc.from)
			assert.ErrorIs(t, err, fs.ErrNotExist, "renamed, not copied")
			require.NoError(t, root.Remove(free))
		})
	}

	t.Run("a name the directory takes as the same one", func(t *testing.T) {
		fold, err := caseInsensitive(root, io.Discard)
		require.NoError(t, err)
		if !fold {
			t.Skip("the temporary directory keeps case")
		}
		write("sub/case.txt", "there\n")
		write("sub/.cargoship-restore-3.tmp", "restored\n")
		err = renameNoReplace(root, p, device{}, "sub/.cargoship-restore-3.tmp", "sub/CASE.TXT")
		assert.ErrorIs(t, err, fs.ErrExist)
		got, err := os.ReadFile(filepath.Join(dir, "sub", "case.txt"))
		require.NoError(t, err)
		assert.True(t, bytes.Equal([]byte("there\n"), got), "what is there is left: %q", got)
	})
}

// TestRenameNoReplace pins the rename a restore publishes with under a
// policy that keeps what is at the destination (#2615), as the platform
// makes it: renameat2 with RENAME_NOREPLACE on Linux, renameatx_np with
// RENAME_EXCL on macOS, an Lstat then a rename elsewhere.
func TestRenameNoReplace(t *testing.T) {
	assertRenameNoReplace(t, nil)
}
