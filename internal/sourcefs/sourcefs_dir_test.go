package sourcefs

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// names is every name in d, sorted.
func names(t *testing.T, d *Dir) []string {
	t.Helper()
	got, err := d.Readdirnames(-1)
	require.NoError(t, err)
	slices.Sort(got)
	return got
}

// TestDir_ReadsTheDirectoryItOpened is #2273's review: a Dir lists, lstats
// and opens below the directory the root holds, so a directory above the
// root, or the root itself, swapped for a link to another tree changes
// nothing it reads (the case probe reads the source through one).
func TestDir_ReadsTheDirectoryItOpened(t *testing.T) {
	canSymlink(t)
	for _, swapped := range []string{"share", filepath.Join("share", "docs")} {
		t.Run(swapped, func(t *testing.T) {
			base, docs := swapTree(t)
			root := Open(docs)
			t.Cleanup(func() { assert.NoError(t, root.Close()) })
			d, err := root.OpenDir()
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, d.Close()) })
			swapForLink(t, filepath.Join(base, swapped), filepath.Join(base, "other", filepath.Base(swapped)))

			assert.Equal(t, docs, d.Path())
			assert.Equal(t, []string{"mine.txt", "sub"}, names(t, d))
			fi, err := d.Lstat("mine.txt")
			require.NoError(t, err)
			assert.Equal(t, int64(len("mine")), fi.Size(), "the root's mine.txt, not the other tree's")
			_, err = d.Lstat("theirs.txt")
			assert.ErrorIs(t, err, fs.ErrNotExist)
			sub, err := d.OpenDir("sub")
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, sub.Close()) })
			assert.Equal(t, filepath.Join(docs, "sub"), sub.Path())
			assert.Equal(t, []string{"deep.txt"}, names(t, sub))
			fi, err = sub.Lstat("deep.txt")
			require.NoError(t, err)
			assert.Equal(t, int64(len("deep")), fi.Size(), "the root's deep.txt, not the other tree's")
		})
	}
}

// TestDir_FollowsNoLink is #2273's review: a link in a Dir is lstat'ed as
// the link, and isn't opened as a directory; OpenDir, by a path, follows a
// link there, as os.Open does.
func TestDir_FollowsNoLink(t *testing.T) {
	canSymlink(t)
	base, docs := swapTree(t)
	other := filepath.Join(base, "other", "docs")
	require.NoError(t, os.Symlink(other, filepath.Join(docs, "ln")))
	root := Open(docs)
	t.Cleanup(func() { assert.NoError(t, root.Close()) })
	d, err := root.OpenDir()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, d.Close()) })

	fi, err := d.Lstat("ln")
	require.NoError(t, err)
	assert.NotZero(t, fi.Mode()&fs.ModeSymlink, "the link itself")
	_, err = d.OpenDir("ln")
	require.Error(t, err, "a link isn't opened as the directory it names")
	_, err = d.OpenDir("mine.txt")
	require.Error(t, err, "nor is a file")

	byPath, err := OpenDir(filepath.Join(docs, "ln"))
	require.NoError(t, err, "a link at the path OpenDir is given is followed")
	t.Cleanup(func() { assert.NoError(t, byPath.Close()) })
	assert.Equal(t, []string{"mine.txt", "sub", "theirs.txt"}, names(t, byPath))
	_, err = OpenDir(filepath.Join(docs, "mine.txt"))
	require.Error(t, err, "a file isn't a directory")
}

// TestDir_RefusesAnythingButOneName is #2273's review: Lstat and OpenDir
// take one name in the directory, so nothing outside it is read.
func TestDir_RefusesAnythingButOneName(t *testing.T) {
	_, docs := swapTree(t)
	d, err := OpenDir(docs)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, d.Close()) })
	for _, name := range []string{"", ".", "..", "sub/deep.txt", filepath.Join("sub", "deep.txt"),
		filepath.Join("..", "..", "other", "docs")} {
		_, err := d.Lstat(name)
		require.Error(t, err, "lstat %q", name)
		assert.Contains(t, err.Error(), "is not a name in the directory")
		_, err = d.OpenDir(name)
		require.Error(t, err, "open %q", name)
		assert.Contains(t, err.Error(), "is not a name in the directory")
	}
}

// TestRoot_OpenDir_OfNoDirectory is #2273's review: a root that isn't a
// directory held open has no Dir, as it has nothing to read below.
func TestRoot_OpenDir_OfNoDirectory(t *testing.T) {
	_, docs := swapTree(t)
	for _, path := range []string{filepath.Join(docs, "mine.txt"), filepath.Join(docs, "missing")} {
		root := Open(path)
		_, err := root.OpenDir()
		require.Error(t, err, path)
		require.NoError(t, root.Close())
	}
}

// TestSameFile is #2273's review: SameFile compares a walk's FileInfo and
// a Dir's, and os.Lstat's, with each other, as os.SameFile compares two of
// os.Lstat's.
func TestSameFile(t *testing.T) {
	_, docs := swapTree(t)
	root := Open(docs)
	t.Cleanup(func() { assert.NoError(t, root.Close()) })
	walked := map[string]fs.FileInfo{}
	require.NoError(t, root.Walk(func(path string, info fs.FileInfo, err error) error {
		require.NoError(t, err)
		rel, err := filepath.Rel(docs, path)
		require.NoError(t, err)
		walked[filepath.ToSlash(rel)] = info
		return nil
	}))
	d, err := root.OpenDir()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, d.Close()) })
	fromDir, err := d.Lstat("mine.txt")
	require.NoError(t, err)
	mine, err := os.Lstat(filepath.Join(docs, "mine.txt"))
	require.NoError(t, err)
	sub, err := os.Lstat(filepath.Join(docs, "sub"))
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		a, b fs.FileInfo
		same bool
	}{
		{"a walk's and os.Lstat's", walked["mine.txt"], mine, true},
		{"os.Lstat's and a walk's", mine, walked["mine.txt"], true},
		{"a Dir's and a walk's", fromDir, walked["mine.txt"], true},
		{"a walk's of a directory and os.Lstat's", walked["sub"], sub, true},
		{"two walk's of two files", walked["mine.txt"], walked["sub/deep.txt"], false},
		{"a walk's and os.Lstat's of two files", walked["sub"], mine, false},
		{"os.Lstat's of two files", mine, sub, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotNil(t, tc.a)
			require.NotNil(t, tc.b)
			assert.Equal(t, tc.same, SameFile(tc.a, tc.b))
		})
	}
}
