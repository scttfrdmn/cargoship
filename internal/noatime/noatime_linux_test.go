//go:build linux

package noatime

import (
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func accessTime(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	st := info.Sys().(*syscall.Stat_t)
	return time.Unix(st.Atim.Sec, st.Atim.Nsec)
}

// TestOpenLeavesAccessTimeAlone is the Linux-real check behind #1516: a read
// through Open leaves a file's access time as it was, where a read through
// os.Open updates it. The file's access time is older than its modification
// time, so relatime (the usual default) updates it on a plain read.
func TestOpenLeavesAccessTimeAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.dat")
	require.NoError(t, os.WriteFile(path, []byte("cargoship-test noatime linux"), 0o600))
	old := time.Now().Add(-400 * 24 * time.Hour).Truncate(time.Second)
	reset := func() {
		t.Helper()
		require.NoError(t, os.Chtimes(path, old, old.Add(time.Hour)))
	}
	read := func(open func(string) (*os.File, error)) {
		t.Helper()
		f, err := open(path)
		require.NoError(t, err)
		_, err = io.ReadAll(f)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}

	reset()
	read(os.Open)
	if accessTime(t, path).Equal(old) {
		t.Skip("this mount doesn't update access times on read (noatime?), so it can't show O_NOATIME's effect")
	}

	reset()
	read(Open)
	assert.True(t, accessTime(t, path).Equal(old), "Open updated the access time: %s, was %s", accessTime(t, path), old)

	reset()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	read(func(string) (*os.File, error) { return OpenInRoot(root, "old.dat") })
	assert.True(t, accessTime(t, path).Equal(old), "OpenInRoot updated the access time: %s, was %s", accessTime(t, path), old)
}
