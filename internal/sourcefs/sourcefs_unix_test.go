//go:build unix

package sourcefs

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// mkfifo makes a FIFO at path.
func mkfifo(path string) error { return unix.Mkfifo(path, 0o600) }

// closeHandle closes a Handle Reopen gave.
func closeHandle(h Handle) { _ = unix.Close(h) }

// deepTree makes a chain of directories named d below root, each in the
// one above, until the path of the deepest is longer than PATH_MAX by
// more than a level, and a file f in each of the last few. It makes each
// relative to the one above, as no path that long can be opened. It
// returns how many it made.
func deepTree(t *testing.T, root string) int {
	t.Helper()
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	depth := 0
	for length := len(root); length < pathMax+8; length += len("/d") {
		require.NoError(t, unix.Mkdirat(fd, "d", 0o700))
		next, err := unix.Openat(fd, "d", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		require.NoError(t, unix.Close(fd))
		fd = next
		depth++
		if length > pathMax-16 {
			f, err := unix.Openat(fd, "f", unix.O_WRONLY|unix.O_CREAT|unix.O_CLOEXEC, 0o600)
			require.NoError(t, err)
			require.NoError(t, unix.Close(f))
		}
	}
	require.NoError(t, unix.Close(fd))
	return depth
}

// openFDs is how many descriptors the process has open, as /dev/fd lists
// them.
func openFDs(t *testing.T) int {
	t.Helper()
	es, err := os.ReadDir("/dev/fd")
	require.NoError(t, err)
	return len(es)
}

// TestWalk_StopsAtPathMax pins #2273's review, I4: a walk goes no deeper
// than a walk by path could. filepath.Walk's lstat of a path PATH_MAX long
// fails, so it gave fn ENAMETOOLONG there and went no further. The walk
// opens each directory relative to the one above, which goes on to any
// depth, so a tree built deep inside a watch path had it hold a handle and
// a path a level, down to the bottom: a cycle used up the agent's
// descriptors or its memory. It now gives fn the same error at the same
// path, and a level holds one handle while the walk is below it: darwin's
// listing of a handle kept a second until the handle was closed.
func TestWalk_StopsAtPathMax(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	depth := deepTree(t, root)

	var want, got []visit
	require.NoError(t, filepath.Walk(root, record(t, root, &want, nil)))
	r := Open(root)
	defer func() { require.NoError(t, r.Close()) }()
	base, deepest := openFDs(t), 0
	rec := record(t, root, &got, nil)
	require.NoError(t, r.Walk(func(path string, info fs.FileInfo, err error) error {
		if info != nil && info.IsDir() {
			deepest = max(deepest, openFDs(t)-base)
		}
		return rec(path, info, err)
	}))
	assert.Equal(t, want, got, "the walk stops where filepath.Walk does, with the error it gives")

	var cut []visit
	for _, v := range got {
		if v.errored {
			cut = append(cut, v)
		}
	}
	require.NotEmpty(t, cut, "a path too long to read")
	for _, v := range cut {
		assert.GreaterOrEqual(t, len(root)+1+len(v.rel), pathMax, "%s is cut short", v.rel)
		assert.Equal(t, filepath.Dir(cut[0].rel), filepath.Dir(v.rel), "the names of one directory, the deepest walked")
	}
	assert.Less(t, strings.Count(cut[0].rel, "d"), depth, "the walk didn't reach the bottom")
	levels := strings.Count(cut[0].rel, "/")
	assert.LessOrEqual(t, deepest, levels+4, "one handle a level, %d levels deep", levels)
}

// TestWalk_SysIsAUnixStat pins what the walk's doc says of its FileInfo on
// Unix (#2273 review): below the root, Sys is an fstatat's *unix.Stat_t, not
// the *syscall.Stat_t os.Lstat gives, so os.SameFile takes it for no file,
// and SameFile compares it with os.Lstat's.
func TestWalk_SysIsAUnixStat(t *testing.T) {
	_, docs := swapTree(t)
	r := Open(docs)
	defer func() { require.NoError(t, r.Close()) }()
	var mine fs.FileInfo
	require.NoError(t, r.Walk(func(path string, info fs.FileInfo, err error) error {
		require.NoError(t, err)
		if filepath.Base(path) == "mine.txt" {
			mine = info
		}
		return nil
	}))
	require.NotNil(t, mine)
	_, ok := mine.Sys().(*unix.Stat_t)
	assert.True(t, ok, "Sys is %T", mine.Sys())
	byPath, err := os.Lstat(filepath.Join(docs, "mine.txt"))
	require.NoError(t, err)
	assert.False(t, os.SameFile(mine, byPath), "os.SameFile takes it for no file")
	assert.True(t, SameFile(mine, byPath))
}
