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
		// Every 10 s, an open of the FIFO for writing that doesn't wait
		// finds Like there, blocked reading it, and lets the read finish:
		// a failure. One that finds no reader (ENXIO) is a Like that is slow,
		// not blocked, so the test waits on (#2034 review round 3). A
		// blocking open there would wait for a reader that never comes.
		for waiting := true; waiting; {
			select {
			case <-done:
				waiting = false
			case <-time.After(10 * time.Second):
				w, werr := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0) // #nosec G304 -- the test's own FIFO
				if werr != nil {
					continue
				}
				_ = w.Close()
				<-done
				t.Fatal("Like read a FIFO named for an entry, and blocked on it")
			}
		}
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}
