//go:build unix

package fleet

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// TestLock_ChecksTheFileAgainOnceLocked pins the #1769 review: Lock checked
// the lock file's names as it opened it, not once it held the lock. A hard
// link made between the two went unseen, so the agent wrote its record
// through the file's other name; and a lock file removed between them was
// held, a lock no agent that creates the file afresh is excluded by. The
// removed case is also the one test of that refusal.
func TestLock_ChecksTheFileAgainOnceLocked(t *testing.T) {
	for _, tc := range []struct {
		name    string
		between func(path string) error
		want    string
		is      error
	}{
		{"a hard link made", func(path string) error { return os.Link(path, path+".other") },
			"is a hard link (one of 2 names of one file)", ErrBaselineLockNotRegular},
		{"the file removed", os.Remove, "was removed as it was opened", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := NewBaselineStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var path string
			s.beforeLock = func(p string) {
				path = p
				if err := tc.between(p); err != nil {
					t.Fatal(err)
				}
			}
			l, err := s.Lock("s3://b/base", "w1")
			if err == nil {
				_ = l.Close()
				t.Fatal("Lock held a lock file that changed between its open and its lock")
			}
			if !strings.Contains(err.Error(), tc.want) || (tc.is != nil && !errors.Is(err, tc.is)) {
				t.Fatalf("Lock = %v, want %q", err, tc.want)
			}
			if fi, err := os.Stat(path + ".other"); err == nil && fi.Size() != 0 {
				t.Errorf("Lock wrote %d bytes through the file's other name", fi.Size())
			}

			// The refused lock isn't held: once the path holds a lock file of
			// its own, the next agent takes it.
			s.beforeLock = nil
			_ = os.Remove(path)
			l, err = s.Lock("s3://b/base", "w1")
			if err != nil {
				t.Fatalf("Lock after the refusal: %v", err)
			}
			_ = l.Close()
		})
	}
}
