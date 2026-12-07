//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package manifestcache

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// TestLoadLastScan_FIFO: a FIFO at the record's path is refused without
// blocking on it (#1639 round 4): the record is opened non-blocking and
// checked through the open file.
func TestLoadLastScan_FIFO(t *testing.T) {
	s, err := NewStore(t.TempDir())
	require.NoError(t, err)
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}
	require.NoError(t, unix.Mkfifo(s.LastScanPath(k), 0o600))
	done := make(chan error, 1)
	go func() {
		_, _, err := s.LoadLastScan(k)
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a regular file")
	case <-time.After(10 * time.Second):
		t.Fatal("LoadLastScan blocked on a FIFO")
	}
}

// TestUpdateLastScan_LockIsALink: a link at the lock's path is never
// followed, so it can't make the agent, which runs as root, create or lock
// a file elsewhere (#1639 round 4).
func TestUpdateLastScan_LockIsALink(t *testing.T) {
	s, err := NewStore(t.TempDir())
	require.NoError(t, err)
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}
	target := s.Dir() + "/elsewhere"
	require.NoError(t, os.Symlink(target, s.lastScanLockPath(k)))
	err = s.UpdateLastScan(k, func(cur LastScan, ok bool) (LastScan, bool) {
		t.Fatal("update must not run without the lock")
		return cur, false
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "lock last scan")
	_, err = os.Lstat(target)
	assert.ErrorIs(t, err, os.ErrNotExist, "nothing was created through the link")
}
