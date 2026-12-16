//go:build windows

package sourcefs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// mkfifo fails: Windows has no FIFOs in its file systems.
func mkfifo(string) error { return errors.New("no FIFOs on Windows") }

// closeHandle closes a Handle Reopen gave.
func closeHandle(h Handle) { _ = windows.CloseHandle(h) }

// TestWalk_BoundsAPathInUTF16Units pins #2273's review, round 2: Windows
// bounds a path in UTF-16 code units, and the walk's bound counted the bytes
// of its UTF-8. So a tree of names outside ASCII was cut short at about a
// third of the length filepath.Walk reads, which it walked to the bottom,
// and a cycle of that watch path failed as unreadable.
func TestWalk_BoundsAPathInUTF16Units(t *testing.T) {
	root := t.TempDir()
	name := strings.Repeat("日", 200) // 200 UTF-16 code units, 600 bytes of UTF-8
	deep := root
	for len(deep) <= pathMax+len(name) {
		deep = filepath.Join(deep, name)
	}
	file := filepath.Join(deep, "f")
	require.NoError(t, os.MkdirAll(deep, 0o700))
	require.NoError(t, os.WriteFile(file, []byte("cargoship-test 2273\n"), 0o600))
	require.Less(t, len(utf16.Encode([]rune(file))), pathMax, "a path Windows reads")

	var want, got []visit
	require.NoError(t, filepath.Walk(root, record(t, root, &want, nil)))
	for _, v := range want {
		require.False(t, v.errored, "filepath.Walk reads %s", v.rel)
	}
	r := Open(root)
	defer func() { require.NoError(t, r.Close()) }()
	require.NoError(t, r.Walk(record(t, root, &got, nil)))
	assert.Equal(t, want, got, "the walk reads the tree filepath.Walk reads, to its bottom")
}
