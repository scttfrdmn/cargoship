//go:build linux

package manifest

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

// fileAccessTime returns path's access time.
func fileAccessTime(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	st := info.Sys().(*syscall.Stat_t)
	return time.Unix(st.Atim.Sec, st.Atim.Nsec)
}

// TestContentHashesLeaveAccessTimeAlone pins #1551: --auto-tier tiers a file
// by its access time, and the content hashes (the --prev-manifest / DVC MD5,
// which runs before the scan, and the --enable-dedup SHA-256) read every file
// with os.Open, so on Linux they made the next --auto-tier upload of the tree
// see each one as just accessed. The file's access time is older than its
// modification time, so relatime (the usual default) updates it on a plain
// read.
func TestContentHashesLeaveAccessTimeAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.dat")
	require.NoError(t, os.WriteFile(path, []byte("cargoship-test manifest hash noatime"), 0o600))
	old := time.Now().Add(-400 * 24 * time.Hour).Truncate(time.Second)
	reset := func() {
		t.Helper()
		require.NoError(t, os.Chtimes(path, old, old.Add(time.Hour)))
	}

	reset()
	f, err := os.Open(path)
	require.NoError(t, err)
	_, err = io.ReadAll(f)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	if fileAccessTime(t, path).Equal(old) {
		t.Skip("this mount doesn't update access times on read (noatime?), so it can't show O_NOATIME's effect")
	}

	for name, hash := range map[string]func() error{
		"ComputeContentHash": func() error { _, err := ComputeContentHash(path); return err },
		"computeContentHashWithStat": func() error {
			_, _, _, err := computeContentHashWithStat(path)
			return err
		},
		"FileDeduplicationIndex.computeFileHash": func() error {
			_, _, _, err := NewFileDeduplicationIndex().computeFileHash(path)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			reset()
			require.NoError(t, hash())
			assert.True(t, fileAccessTime(t, path).Equal(old), "%s updated the access time: %s, was %s",
				name, fileAccessTime(t, path), old)
		})
	}
}
