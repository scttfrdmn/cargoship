//go:build linux

package resume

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

// accessTime returns path's access time.
func accessTime(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	st := info.Sys().(*syscall.Stat_t)
	return time.Unix(st.Atim.Unix())
}

// TestValidatorHashesLeaveAccessTimeAlone pins #1551 for the resume
// validator: it hashed each source file through os.Open, so on Linux it made a
// later --auto-tier upload of the tree see every file it read as just
// accessed. The file's access time is older than its modification time, so
// relatime (the usual default) updates it on a plain read.
func TestValidatorHashesLeaveAccessTimeAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.dat")
	require.NoError(t, os.WriteFile(path, []byte("cargoship-test resume validator noatime"), 0o600))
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
	if accessTime(t, path).Equal(old) {
		t.Skip("this mount doesn't update access times on read (noatime?), so it can't show O_NOATIME's effect")
	}

	reset()
	hash, err := ComputeFileHash(path)
	require.NoError(t, err)

	for name, read := range map[string]func() error{
		"ComputeFileHash": func() error { _, err := ComputeFileHash(path); return err },
		"ComputeDirectoryHashes": func() error {
			hashes, err := ComputeDirectoryHashes(dir)
			require.Len(t, hashes, 1)
			return err
		},
		"ValidateSourceFiles": func() error {
			r, err := ValidateSourceFiles(&UploadState{SourceDir: dir, FileHashes: map[string]string{"old.dat": hash},
				Settings: &UploadSettings{}})
			if err == nil {
				require.Equal(t, []string{"old.dat"}, r.UnchangedFiles, "the file was hashed")
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			reset()
			require.NoError(t, read())
			assert.True(t, accessTime(t, path).Equal(old), "%s updated the access time: %s, was %s",
				name, accessTime(t, path), old)
		})
	}
}
