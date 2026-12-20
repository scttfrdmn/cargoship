//go:build linux || darwin

package manifest

import (
	"os"
	"sync/atomic"
	"testing"
	"time"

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

// TestBatchRestore_ACaseInsensitiveSubdirectoryWithoutTheKernelsRename is
// #2615's pair where the kernel can't refuse to replace in the rename
// (errNoExclusiveRename), as on Windows or NFS, and the publish looks with
// an Lstat, then renames. Each frame group, and each direct object's file,
// is published by a goroutine of its own. So both sub/A.txt and sub/a.txt
// could pass the Lstat before either renamed, and the second replaced the
// first, as the Windows smoke lane found. The restore's publishes there take
// a lock, and so happen one at a time. Here the two publishes are released
// together. A chunk's files are published one after another, so its first
// file waits only a moment.
func TestBatchRestore_ACaseInsensitiveSubdirectoryWithoutTheKernelsRename(t *testing.T) {
	was := renameatExcl
	t.Cleanup(func() { renameatExcl = was })
	renameatExcl = func(int, string, int, string) error { return unix.EINVAL }
	for _, layout := range []string{"chunked", "framed", "direct"} {
		for policy, name := range map[ExistingFilePolicy]string{ExistingRefuse: "refuse", ExistingSkip: "skip-existing"} {
			t.Run(layout+"/"+name, func(t *testing.T) {
				var arrived atomic.Int32
				both := make(chan struct{})
				together := func(*os.Root, string) error {
					if arrived.Add(1) == 2 {
						close(both)
					}
					select {
					case <-both:
					case <-time.After(500 * time.Millisecond):
					}
					return nil
				}
				assertNoMerge2615(t, layout, policy, together)
			})
		}
	}
}
