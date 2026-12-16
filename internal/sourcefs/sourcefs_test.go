package sourcefs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// visit is what a walk gave fn for one path: the path relative to the
// walk's root, its type, its size if it is a regular file, and whether fn
// was given an error.
type visit struct {
	rel     string
	typ     fs.FileMode
	size    int64
	errored bool
}

// record is a WalkFunc that appends what it is given to *got, below root,
// and answers with skip(rel, info) (nil when skip is nil).
func record(t *testing.T, root string, got *[]visit, skip func(rel string, info fs.FileInfo) error) filepath.WalkFunc {
	t.Helper()
	return func(path string, info fs.FileInfo, err error) error {
		rel, rerr := filepath.Rel(root, path)
		require.NoError(t, rerr)
		v := visit{rel: filepath.ToSlash(rel), errored: err != nil}
		if info != nil {
			v.typ = info.Mode().Type()
			if info.Mode().IsRegular() {
				v.size = info.Size()
			}
		}
		*got = append(*got, v)
		if skip != nil && info != nil {
			return skip(v.rel, info)
		}
		return nil
	}
}

// canSymlink skips the test where a symbolic link can't be made, as on
// Windows without the privilege.
func canSymlink(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Symlink(dir, filepath.Join(dir, "probe")); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
}

// writeTree makes the files in files, each path relative to root holding
// its contents, and the directories they are in.
func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
	}
}

// TestWalk_IsFilepathWalk: a walk of a root is filepath.Walk's of its path,
// for a tree that doesn't change: the same paths, in the same order, with
// the same types and sizes, the same errors, and fn's SkipDir and SkipAll
// taken alike.
func TestWalk_IsFilepathWalk(t *testing.T) {
	canSymlink(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	writeTree(t, root, map[string]string{
		"a.txt": "a", "b/c.txt": "cc", "b/d/e.txt": "eee", "b/z.txt": "z", "f/g.txt": "gggg", "skip/h.txt": "h",
	})
	require.NoError(t, os.Mkdir(filepath.Join(root, "empty"), 0o750))
	require.NoError(t, os.Symlink(filepath.Join(root, "a.txt"), filepath.Join(root, "link-to-file")))
	require.NoError(t, os.Symlink(filepath.Join(root, "b"), filepath.Join(root, "link-to-dir")))
	if runtime.GOOS != "windows" {
		require.NoError(t, mkfifo(filepath.Join(root, "b", "fifo")))
	}

	for _, tc := range []struct {
		name string
		skip func(rel string, info fs.FileInfo) error
	}{
		{"everything", nil},
		{"a directory skipped", func(rel string, _ fs.FileInfo) error {
			if rel == "skip" {
				return filepath.SkipDir
			}
			return nil
		}},
		{"the rest of a directory skipped from a file", func(rel string, _ fs.FileInfo) error {
			if rel == "b/c.txt" {
				return filepath.SkipDir
			}
			return nil
		}},
		{"everything after a file skipped", func(rel string, _ fs.FileInfo) error {
			if rel == "b/d/e.txt" {
				return filepath.SkipAll
			}
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var want, got []visit
			require.NoError(t, filepath.Walk(root, record(t, root, &want, tc.skip)))
			r := Open(root)
			defer func() { require.NoError(t, r.Close()) }()
			require.NoError(t, r.Walk(record(t, root, &got, tc.skip)))
			assert.Equal(t, want, got)
		})
	}
}

// TestWalk_ARootThatIsNoDirectory: a root that is a file, a link or missing
// is given to fn as filepath.Walk gives it.
func TestWalk_ARootThatIsNoDirectory(t *testing.T) {
	canSymlink(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "f.txt")
	require.NoError(t, os.WriteFile(file, []byte("f"), 0o600))
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(dir, link))
	for name, path := range map[string]string{"a file": file, "a link": link, "missing": filepath.Join(dir, "none")} {
		t.Run(name, func(t *testing.T) {
			var want, got []visit
			require.NoError(t, filepath.Walk(path, record(t, path, &want, nil)))
			r := Open(path)
			defer func() { require.NoError(t, r.Close()) }()
			require.NoError(t, r.Walk(record(t, path, &got, nil)))
			assert.Equal(t, want, got)
			_, err := r.Reopen()
			assert.Error(t, err, "only a directory can be opened again")
		})
	}
}

// swapTree makes base/share/docs, holding mine.txt, and base/other/docs,
// holding a mine.txt of another size and theirs.txt, and returns base and the
// docs under share.
func swapTree(t *testing.T) (base, docs string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	writeTree(t, base, map[string]string{
		"share/docs/mine.txt": "mine", "share/docs/sub/deep.txt": "deep",
		"other/docs/mine.txt": "not mine at all", "other/docs/theirs.txt": "theirs", "other/docs/sub/deep.txt": "outside",
	})
	return base, filepath.Join(base, "share", "docs")
}

// swapForLink renames dir away and puts a link to to in its place. Windows
// can refuse to rename a directory a handle is open in; the swap is then not
// made, and the test goes on: the walk reads the tree it opened either way.
func swapForLink(t *testing.T, dir, to string) {
	t.Helper()
	if err := os.Rename(dir, dir+".old"); err != nil {
		if runtime.GOOS == "windows" && errors.Is(err, fs.ErrPermission) {
			t.Logf("Windows refused to rename %s, which a handle is open in: %v", dir, err)
			return
		}
		require.NoError(t, err)
	}
	require.NoError(t, os.Symlink(to, dir))
}

// TestWalk_ReadsTheDirectoryItOpened is #2273's premise: once a root is
// open, a directory above it, or the root itself, swapped for a link to
// another tree changes nothing the walk reads, before the walk or during
// it. filepath.Walk of the path read the other tree.
func TestWalk_ReadsTheDirectoryItOpened(t *testing.T) {
	canSymlink(t)
	want := []visit{
		{rel: ".", typ: fs.ModeDir}, {rel: "mine.txt", size: 4}, {rel: "sub", typ: fs.ModeDir}, {rel: "sub/deep.txt", size: 4},
	}
	for _, tc := range []struct {
		name    string
		swapped func(base string) (dir, to string)
		during  bool // swapped during the walk, once it has read mine.txt
	}{
		{"a directory above it, before the walk", func(base string) (string, string) {
			return filepath.Join(base, "share"), filepath.Join(base, "other")
		}, false},
		{"the root itself, before the walk", func(base string) (string, string) {
			return filepath.Join(base, "share", "docs"), filepath.Join(base, "other", "docs")
		}, false},
		{"a directory above it, during the walk", func(base string) (string, string) {
			return filepath.Join(base, "share"), filepath.Join(base, "other")
		}, true},
		{"the root itself, during the walk", func(base string) (string, string) {
			return filepath.Join(base, "share", "docs"), filepath.Join(base, "other", "docs")
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, docs := swapTree(t)
			r := Open(docs)
			defer func() { require.NoError(t, r.Close()) }()
			before, err := r.Stat()
			require.NoError(t, err)
			dir, to := tc.swapped(base)
			if !tc.during {
				swapForLink(t, dir, to)
			}
			var got []visit
			rec := record(t, docs, &got, nil)
			require.NoError(t, r.Walk(func(path string, info fs.FileInfo, err error) error {
				if tc.during && filepath.Base(path) == "mine.txt" {
					swapForLink(t, dir, to)
				}
				return rec(path, info, err)
			}))
			assert.Equal(t, want, got, "the walk reads the tree it opened, none of the other")

			now, err := r.Stat()
			require.NoError(t, err)
			assert.True(t, os.SameFile(before, now), "the root is the directory it opened")
			h, err := r.Reopen()
			require.NoError(t, err, "the directory it opened can be opened again")
			closeHandle(h)
		})
	}
}

// TestWalkEntry_ADirectoryThatIsALinkByTheOpenIsGivenAsTheLink: a directory
// the walk lstat'ed, swapped for a link before it opens it, is given to fn as
// the link it is, and not walked into. filepath.Walk listed the link's
// target.
func TestWalkEntry_ADirectoryThatIsALinkByTheOpenIsGivenAsTheLink(t *testing.T) {
	canSymlink(t)
	base, docs := swapTree(t)
	sub := filepath.Join(docs, "sub")
	dirInfo, err := os.Lstat(sub)
	require.NoError(t, err)
	r := Open(docs)
	defer func() { require.NoError(t, r.Close()) }()
	swapForLink(t, sub, filepath.Join(base, "other", "docs", "sub"))
	if _, err := os.Lstat(sub + ".old"); err != nil {
		t.Skip("the swap wasn't made")
	}

	parent, err := reopenDir(r.dir)
	require.NoError(t, err)
	defer func() { _ = parent.Close() }()
	var got []visit
	walked, err := walkEntry(parent, "sub", sub, dirInfo, record(t, docs, &got, nil))
	require.NoError(t, err)
	assert.Equal(t, []visit{{rel: "sub", typ: fs.ModeSymlink}}, got)
	assert.False(t, walked.IsDir(), "walked as the link, so a SkipDir from fn skips the rest of its directory")
}

// TestOpen_AnUnreadableRoot: a root that can't be read is no error at
// Open; Walk gives fn the error for it, as filepath.Walk does.
func TestOpen_AnUnreadableRoot(t *testing.T) {
	r := Open(filepath.Join(t.TempDir(), "none"))
	defer func() { require.NoError(t, r.Close()) }()
	assert.True(t, errors.Is(r.Err(), fs.ErrNotExist))
	_, err := r.Stat()
	assert.True(t, errors.Is(err, fs.ErrNotExist))
	var calls int
	err = r.Walk(func(_ string, info fs.FileInfo, err error) error {
		calls++
		assert.Nil(t, info)
		return err
	})
	assert.True(t, errors.Is(err, fs.ErrNotExist))
	assert.Equal(t, 1, calls)
}
