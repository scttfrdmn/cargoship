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

// TestLoadRewrites_ALinkIsNotFollowed: a link at the record's path is
// refused, not followed, as LoadLastScan refuses one (#1758 round 5). The
// agent runs as root, and a record it follows elsewhere could vouch for
// versions this writer never listed.
func TestLoadRewrites_ALinkIsNotFollowed(t *testing.T) {
	s, err := NewStore(t.TempDir())
	require.NoError(t, err)
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}
	elsewhere, err := NewStore(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, elsewhere.SaveRewrites(k, []Rewrite{{UploadID: "v1", At: time.Now(), Objects: []string{"o"}}}))
	require.NoError(t, os.Symlink(elsewhere.RewritesPath(k), s.RewritesPath(k)))

	rs, err := s.LoadRewrites(k)
	require.Error(t, err, "the link was followed: %v", rs)
	assert.Contains(t, err.Error(), "isn't followed")
}

// TestLoadRewrites_FIFO: a FIFO at the record's path is refused without
// blocking on it (#1758 round 5).
func TestLoadRewrites_FIFO(t *testing.T) {
	s, err := NewStore(t.TempDir())
	require.NoError(t, err)
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}
	require.NoError(t, unix.Mkfifo(s.RewritesPath(k), 0o600))
	done := make(chan error, 1)
	go func() {
		_, err := s.LoadRewrites(k)
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a regular file")
	case <-time.After(10 * time.Second):
		t.Fatal("LoadRewrites blocked on a FIFO")
	}
}
