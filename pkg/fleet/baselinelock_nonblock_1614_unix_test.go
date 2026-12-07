//go:build unix

package fleet

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// TestOpenLock_ReadOnlyDoesNotWaitOnANamedPipe pins the #1719 follow-up:
// openLockFile looks for a named pipe before its read-only open, but one put
// at the path after that look made the open wait for a writer, and the agent
// hung. The read-only open doesn't wait, and what it opened is then refused
// as not a regular file.
func TestOpenLock_ReadOnlyDoesNotWaitOnANamedPipe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	if err := makeFIFO(path); err != nil {
		t.Skipf("can't make a named pipe here: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		f, err := openLock(path, false)
		if err == nil {
			_ = f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, ErrBaselineLockNotRegular) {
			t.Errorf("openLock(read-only) of a named pipe = %v; want it opened, or refused as not a regular file", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the read-only open of a named pipe is still waiting for a writer after 5s")
	}
}
