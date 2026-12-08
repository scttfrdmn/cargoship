//go:build darwin || linux

package manifestcache

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStore_Like_ReadsOnlyRegularFiles pins #2034 review L3: Like reads
// only a regular file named for an entry. A link of that name, to an entry
// of a key Like would return, isn't followed. Nor is a FIFO of that name
// read, which would block Like, and the cycle, until something wrote to it.
func TestStore_Like_ReadsOnlyRegularFiles(t *testing.T) {
	k := testKey()
	variant := k
	variant.SourcePath = strings.ToUpper(k.SourcePath)
	same := func(p string) bool { return strings.EqualFold(p, k.SourcePath) }

	t.Run("a link to an entry", func(t *testing.T) {
		s, elsewhere := newTestStore(t), newTestStore(t)
		require.NoError(t, elsewhere.Save(variant, testManifest(), "0.52.0"))
		require.NoError(t, os.Symlink(filepath.Join(elsewhere.Dir(), variant.filename()),
			filepath.Join(s.Dir(), variant.filename())))
		got, err := s.Like(k, same)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("a FIFO", func(t *testing.T) {
		s := newTestStore(t)
		fifo := filepath.Join(s.Dir(), variant.filename())
		require.NoError(t, syscall.Mkfifo(fifo, 0o600))
		var got []Key
		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			got, err = s.Like(k, same)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			// Let the blocked read finish, then fail.
			if w, werr := os.OpenFile(fifo, os.O_WRONLY, 0); werr == nil { // #nosec G304 -- the test's own FIFO
				_ = w.Close()
			}
			<-done
			t.Fatal("Like read a FIFO named for an entry, and blocked on it")
		}
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}
