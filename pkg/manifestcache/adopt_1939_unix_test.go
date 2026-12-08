//go:build !windows

package manifestcache

import (
	"os"
	"path/filepath"
	"testing"
)

// TestAdopt_NothingToMoveTakesNoLock pins #1961's review, M1: Adopt took
// to's entry lock, which creates its lock file, before it looked for an
// entry under from. In a cache directory the agent can't write, it then
// failed with "lock entry: … permission denied" with nothing to move, and
// the cycle of a write-only writer with a relative watch path was refused
// for an entry that didn't exist, where one with an absolute path got the
// new-dataset warning. With no cache directory at all, as on a fresh
// install, it created one. With nothing under from it now returns before
// the lock.
func TestAdopt_NothingToMoveTakesNoLock(t *testing.T) {
	from, to := keysAsWrittenAndAbsolute()

	t.Run("a directory it can't write", func(t *testing.T) {
		s := newTestStore(t)
		if err := os.Chmod(s.Dir(), 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(s.Dir(), 0o700) })
		if moved, err := s.Adopt(from, to); err != nil || moved {
			t.Errorf("Adopt with no entry to move = %v, %v; want false, nil", moved, err)
		}
	})

	t.Run("no directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "manifest-cache")
		s, err := NewStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		if moved, err := s.Adopt(from, to); err != nil || moved {
			t.Errorf("Adopt with no entry to move = %v, %v; want false, nil", moved, err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("Adopt created the cache directory with nothing to move: %v", err)
		}
	})
}
