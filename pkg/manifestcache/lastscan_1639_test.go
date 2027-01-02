package manifestcache

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/keep"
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
	anchorAt := at.Add(-time.Hour)
	require.NoError(t, s.SaveLastScan(LastScan{Key: k, Files: 10, At: at, Anchor: 12, AnchorAt: anchorAt}))
	ls, ok, err := s.LoadLastScan(k)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 10, ls.Files)
	assert.True(t, ls.At.Equal(at))
	assert.Equal(t, 12, ls.Anchor)
	assert.True(t, ls.AnchorAt.Equal(anchorAt))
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
	t.Run("no count", func(t *testing.T) {
		// #1639 round 3: a record without its files field read as a count
		// of 0, which every scan is within the cap of.
		s, err := NewStore(t.TempDir())
		require.NoError(t, err)
		at := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
		raw, err := json.Marshal(struct {
			Key      Key       `json:"key"`
			At       time.Time `json:"at"`
			Anchor   int       `json:"anchor"`
			AnchorAt time.Time `json:"anchor_at"`
		}{k, at, 10, at})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(s.LastScanPath(k), raw, 0o600))
		_, ok, err := s.LoadLastScan(k)
		assert.Error(t, err, "no count is no record, not a count of 0")
		assert.False(t, ok)
	})
	t.Run("no anchor", func(t *testing.T) {
		// #1639 round 4: a record with its count but no anchor is no record.
		// Without the check the load would dereference a nil anchor.
		s, err := NewStore(t.TempDir())
		require.NoError(t, err)
		at := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
		raw, err := json.Marshal(struct {
			Key   Key       `json:"key"`
			Files int       `json:"files"`
			At    time.Time `json:"at"`
		}{k, 10, at})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(s.LastScanPath(k), raw, 0o600))
		var ls LastScan
		var ok bool
		require.NotPanics(t, func() { ls, ok, err = s.LoadLastScan(k) })
		assert.Error(t, err, "no anchor is no record")
		assert.False(t, ok)
		assert.Zero(t, ls)
	})
	t.Run("another key's", func(t *testing.T) {
		s, err := NewStore(t.TempDir())
		require.NoError(t, err)
		other := k
		other.SourcePath = "/elsewhere"
		require.NoError(t, s.SaveLastScan(scanOf(other, 7)))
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
		// #1639 round 4: the link names a valid record for this key, so only
		// not following it refuses it.
		elsewhere, err := NewStore(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, elsewhere.SaveLastScan(scanOf(k, 9)))
		target := elsewhere.LastScanPath(k)
		valid, err := os.ReadFile(target)
		require.NoError(t, err)
		_, ok, err := elsewhere.LoadLastScan(k)
		require.NoError(t, err)
		require.True(t, ok, "the link's target is a valid record")
		require.NoError(t, os.Symlink(target, s.LastScanPath(k)))

		_, ok, err = s.LoadLastScan(k)
		assert.Error(t, err, "a link is not followed")
		assert.False(t, ok)

		// #3170 review, round 3: a record a read refuses is kept as it is, a
		// link too: the save replaced it, and neither follows it.
		require.ErrorIs(t, s.SaveLastScan(scanOf(k, 3)), keep.ErrKept)
		got, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, string(valid), string(got), "the save didn't write through the link")
		fi, err := os.Lstat(s.LastScanPath(k))
		require.NoError(t, err)
		assert.Equal(t, os.ModeSymlink, fi.Mode().Type(), "and kept it")
		require.NoError(t, os.Remove(s.LastScanPath(k)), "the way on")
		require.NoError(t, s.SaveLastScan(scanOf(k, 3)))
		ls, ok, err := s.LoadLastScan(k)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, 3, ls.Files)
	})
}

// scanOf is a record of n files for k, anchored at n, now.
func scanOf(k Key, n int) LastScan {
	now := time.Now()
	return LastScan{Key: k, Files: n, At: now, Anchor: n, AnchorAt: now}
}

// TestLastScan_InvalidCountIsNoRecord: a record whose anchor is below its
// count, or with no time, or a negative count, is no record (#1639 round 3).
func TestLastScan_InvalidCountIsNoRecord(t *testing.T) {
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}
	now := time.Now()
	for name, ls := range map[string]LastScan{
		"anchor below the count": {Key: k, Files: 10, At: now, Anchor: 9, AnchorAt: now},
		"no anchor time":         {Key: k, Files: 10, At: now, Anchor: 10},
		"a negative count":       {Key: k, Files: -1, At: now, Anchor: 10, AnchorAt: now},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := NewStore(t.TempDir())
			require.NoError(t, err)
			require.NoError(t, s.SaveLastScan(ls))
			_, ok, err := s.LoadLastScan(k)
			assert.Error(t, err)
			assert.False(t, ok)
		})
	}
}
