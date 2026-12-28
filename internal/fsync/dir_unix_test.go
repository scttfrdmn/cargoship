//go:build unix

package fsync

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestUnsupported pins #2960 review round 2, item 5: only EINVAL and ENOTSUP
// were taken as a filesystem that can't sync. On darwin EOPNOTSUPP (102) is
// not ENOTSUP (45), and SMB and FUSE mounts answer EOPNOTSUPP or ENOSYS, so
// a save that worked in v0.55.0, with no sync at all, failed there.
func TestUnsupported(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{syscall.EINVAL, true},
		{syscall.ENOTSUP, true},
		{syscall.EOPNOTSUPP, true},
		{syscall.ENOSYS, true},
		{&os.PathError{Op: "sync", Path: "/x", Err: syscall.EOPNOTSUPP}, true},
		{fmt.Errorf("wrapped: %w", syscall.ENOSYS), true},
		{syscall.EIO, false},
		{syscall.ENOSPC, false},
		{syscall.EACCES, false},
	} {
		if got := unsupported(tc.err); got != tc.want {
			t.Errorf("unsupported(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// TestSyncDir_ADirectoryItCantOpenIsNoError pins #2960 review round 2, item
// 5: a directory the process may write but not read (-wx) can't be opened to
// sync, and that failed the save, which v0.55.0, with no sync, made. The
// sync of a directory is best-effort: an open that fails is no error.
func TestSyncDir_ADirectoryItCantOpenIsNoError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any directory")
	}
	dir := filepath.Join(t.TempDir(), "wx")
	if err := os.Mkdir(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := os.Open(dir); err == nil { //nolint:gosec // the test's own temp dir
		t.Skip("this filesystem opens a -wx directory")
	}
	if err := syncDir(dir); err != nil {
		t.Errorf("syncDir of a directory it can't open = %v, want no error", err)
	}
}
