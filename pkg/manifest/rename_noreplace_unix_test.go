//go:build linux || darwin

package manifest

import (
	"testing"

	"golang.org/x/sys/unix"
)

// TestRenameNoReplace_WithoutTheKernelsRename pins renameNoReplace where the
// kernel or the filesystem has no rename that refuses to replace (#2615):
// renameat2 answers EINVAL on NFS and ENOSYS on a kernel before 3.15, and
// renameatx_np ENOTSUP on a filesystem without RENAME_EXCL. An Lstat then a
// rename makes the same refusals.
func TestRenameNoReplace_WithoutTheKernelsRename(t *testing.T) {
	for _, errno := range []unix.Errno{unix.EINVAL, unix.ENOSYS, unix.ENOTSUP} {
		t.Run(errno.Error(), func(t *testing.T) {
			was := renameatExcl
			t.Cleanup(func() { renameatExcl = was })
			renameatExcl = func(int, string, int, string) error { return errno }
			assertRenameNoReplace(t)
		})
	}
}
