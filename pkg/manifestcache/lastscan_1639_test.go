package manifestcache

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLastScan_RoundTrip: a recorded count reads back for its key only, and
// the file is the owner's alone (#1639 review).
func TestLastScan_RoundTrip(t *testing.T) {
	s, err := NewStore(t.TempDir())
	require.NoError(t, err)
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}

	_, ok, err := s.LoadLastScan(k)
	require.NoError(t, err)
	assert.False(t, ok, "nothing recorded yet")

	at := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	require.NoError(t, s.SaveLastScan(k, 10, at))
	ls, ok, err := s.LoadLastScan(k)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 10, ls.Files)
	assert.True(t, ls.At.Equal(at))
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(s.LastScanPath(k))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	}
	leftovers, err := filepath.Glob(filepath.Join(s.Dir(), ".lastscan-*"))
	require.NoError(t, err)
	assert.Empty(t, leftovers, "the temporary file is renamed into place")
	entries, err := filepath.Glob(filepath.Join(s.Dir(), "*.json"))
	require.NoError(t, err)
	assert.Empty(t, entries, "a last scan is never taken for an entry")

	other := k
	other.WriterID = "w2"
	_, ok, err = s.LoadLastScan(other)
	require.NoError(t, err)
	assert.False(t, ok, "another key has its own record")

	require.NoError(t, s.Delete(k))
	_, ok, err = s.LoadLastScan(k)
	require.NoError(t, err)
	assert.False(t, ok, "Delete removes the record with the entry")
}

// TestLastScan_UnusableIsNoRecord: a record that is corrupt, for another key,
// or not a regular file is an error, never a count of 0, and a link at the
// record's name is neither read nor written through (#1639 review, as #1719
// learned for the agent, which runs as root).
func TestLastScan_UnusableIsNoRecord(t *testing.T) {
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}
	t.Run("corrupt", func(t *testing.T) {
		s, err := NewStore(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(s.LastScanPath(k), []byte("{not json"), 0o600))
		ls, ok, err := s.LoadLastScan(k)
		assert.Error(t, err)
		assert.False(t, ok)
		assert.Zero(t, ls.Files)
	})
	t.Run("another key's", func(t *testing.T) {
		s, err := NewStore(t.TempDir())
		require.NoError(t, err)
		other := k
		other.SourcePath = "/elsewhere"
		require.NoError(t, s.SaveLastScan(other, 7, time.Now()))
		require.NoError(t, os.Rename(s.LastScanPath(other), s.LastScanPath(k)))
		_, ok, err := s.LoadLastScan(k)
		assert.Error(t, err)
		assert.False(t, ok)
	})
	t.Run("a link", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symbolic links need privileges on Windows")
		}
		s, err := NewStore(t.TempDir())
		require.NoError(t, err)
		target := filepath.Join(t.TempDir(), "elsewhere")
		require.NoError(t, os.WriteFile(target, []byte("cargoship-test keep\n"), 0o600))
		require.NoError(t, os.Symlink(target, s.LastScanPath(k)))

		_, ok, err := s.LoadLastScan(k)
		assert.Error(t, err, "a link is not followed")
		assert.False(t, ok)

		require.NoError(t, s.SaveLastScan(k, 3, time.Now()))
		got, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, "cargoship-test keep\n", string(got), "the save replaced the link and didn't write through it")
		fi, err := os.Lstat(s.LastScanPath(k))
		require.NoError(t, err)
		assert.True(t, fi.Mode().IsRegular())
		ls, ok, err := s.LoadLastScan(k)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, 3, ls.Files)
	})
}
