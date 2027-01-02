package manifestcache

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/keep"
)

// TestUpdateLastScan: update gets the record on disk, or false when there is
// none or it can't be used, and what it returns is written, under its key,
// only when it says so (#1639 round 4).
func TestUpdateLastScan(t *testing.T) {
	s, err := NewStore(t.TempDir())
	require.NoError(t, err)
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}
	at := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	var calls int
	require.NoError(t, s.UpdateLastScan(k, func(cur LastScan, ok bool) (LastScan, bool) {
		calls++
		assert.False(t, ok, "nothing recorded yet")
		assert.Zero(t, cur)
		return LastScan{Files: 10, At: at, Anchor: 10, AnchorAt: at}, true
	}))
	assert.Equal(t, 1, calls)
	ls, ok, err := s.LoadLastScan(k)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, k, ls.Key, "the record is written under k, whatever update returns")
	assert.Equal(t, 10, ls.Anchor)

	before, err := os.ReadFile(s.LastScanPath(k))
	require.NoError(t, err)
	require.NoError(t, s.UpdateLastScan(k, func(cur LastScan, ok bool) (LastScan, bool) {
		assert.True(t, ok)
		assert.Equal(t, 10, cur.Files)
		cur.Files = 3
		return cur, false
	}))
	after, err := os.ReadFile(s.LastScanPath(k))
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "an update that says not to write writes nothing")

	// #3170 review, round 4, rule C: a damaged record, a cache's, is
	// replaced by the fresh scan's count, and the replacement noted. Round
	// 3 kept it, and that was the error.
	require.NoError(t, os.WriteFile(s.LastScanPath(k), []byte("{not json"), 0o600))
	require.NoError(t, s.UpdateLastScan(k, func(cur LastScan, ok bool) (LastScan, bool) {
		assert.False(t, ok, "a corrupt record is no record")
		assert.Zero(t, cur, "and never a count of 0")
		return LastScan{Files: 4, At: at, Anchor: 4, AnchorAt: at}, true
	}))
	ls, ok, err = s.LoadLastScan(k)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 4, ls.Anchor, "the fresh scan's count replaces the damaged record")
	notes := s.TakeReplaced(k)
	require.Len(t, notes, 1)
	assert.Contains(t, notes[0], "replaced the manifest cache's last scan, "+s.LastScanPath(k)+", which was damaged")

	// One it can't read, a cache's too, is kept, and that is the error.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		require.NoError(t, os.Chmod(s.LastScanPath(k), 0o000))
		require.ErrorIs(t, s.UpdateLastScan(k, func(LastScan, bool) (LastScan, bool) {
			return LastScan{Files: 5, At: at, Anchor: 5, AnchorAt: at}, true
		}), keep.ErrKept)
		require.NoError(t, os.Chmod(s.LastScanPath(k), 0o600))
	}

	_, err = os.Stat(s.lastScanLockPath(k))
	assert.NoError(t, err, "the lock file stays behind")
	assert.True(t, strings.HasSuffix(s.lastScanLockPath(k), ".lastscan.lock"))
	entries, err := filepath.Glob(filepath.Join(s.Dir(), "*.json"))
	require.NoError(t, err)
	assert.Empty(t, entries, "a lock file is never taken for an entry")
}

// TestUpdateLastScan_Serialized: updates that run at once each see what the
// one before wrote, so none is lost (#1639 round 4). Without the lock, two
// that read the same record each write their own change over the other's.
func TestUpdateLastScan_Serialized(t *testing.T) {
	s, err := NewStore(t.TempDir())
	require.NoError(t, err)
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}
	at := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	const n = 40
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- s.UpdateLastScan(k, func(cur LastScan, ok bool) (LastScan, bool) {
				if !ok {
					cur = LastScan{At: at, AnchorAt: at}
				}
				time.Sleep(time.Millisecond) // widen the window a lost update needs
				cur.Files++
				cur.Anchor++
				return cur, true
			})
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	ls, ok, err := s.LoadLastScan(k)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, n, ls.Anchor, "every update saw the one before it")
}

// TestUpdateLastScan_NoDir: a cache dir that can't be made fails the update,
// and update isn't called.
func TestUpdateLastScan_NoDir(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	s := &Store{dir: filepath.Join(file, "cache")}
	err := s.UpdateLastScan(Key{Bucket: "b"}, func(LastScan, bool) (LastScan, bool) {
		t.Fatal("update must not run without a record dir")
		return LastScan{}, false
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "create cache dir")
}

// TestLoadLastScan_NotARegularFile: a directory at the record's path isn't
// read, and is no record (#1639 round 4).
func TestLoadLastScan_NotARegularFile(t *testing.T) {
	s, err := NewStore(t.TempDir())
	require.NoError(t, err)
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}
	require.NoError(t, os.Mkdir(s.LastScanPath(k), 0o700))
	_, ok, err := s.LoadLastScan(k)
	require.Error(t, err)
	assert.False(t, ok)
}

// TestLoadLastScan_Oversized: a record is read only up to maxLastScanBytes,
// so a huge file at its path is corrupt, not read whole (#1639 round 4).
func TestLoadLastScan_Oversized(t *testing.T) {
	s, err := NewStore(t.TempDir())
	require.NoError(t, err)
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}
	at := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	require.NoError(t, s.SaveLastScan(LastScan{Key: k, Files: 1, At: at, Anchor: 1, AnchorAt: at}))
	data, err := os.ReadFile(s.LastScanPath(k))
	require.NoError(t, err)
	padded := append([]byte(strings.Repeat(" ", maxLastScanBytes)), data...)
	require.NoError(t, os.WriteFile(s.LastScanPath(k), padded, 0o600))
	_, ok, err := s.LoadLastScan(k)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "corrupt")
	assert.False(t, ok)
}
