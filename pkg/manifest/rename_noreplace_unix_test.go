//go:build linux || darwin

package manifest

import (
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// TestRenameNoReplace_WithoutTheKernelsRename pins renameNoReplace where the
// kernel or the filesystem has no rename that refuses to replace (#2615):
// renameat2 answers EINVAL on NFS and ENOSYS on a kernel before 3.15, and
// renameatx_np ENOTSUP on a filesystem without RENAME_EXCL. Docker's default
// seccomp profile, and older ones, answer a syscall they don't know with
// EPERM (the #2640 review): every publish failed there, where renameat
// worked. An Lstat then a rename makes the same refusals.
func TestRenameNoReplace_WithoutTheKernelsRename(t *testing.T) {
	for _, errno := range []unix.Errno{unix.EINVAL, unix.ENOSYS, unix.ENOTSUP, unix.EPERM} {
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

// forceNoExclusiveRename makes the kernel's rename that refuses to replace
// answer EINVAL, as NFS's does, for the rest of the test, and returns how
// many times it was asked.
func forceNoExclusiveRename(t *testing.T) *atomic.Int32 {
	t.Helper()
	was := renameatExcl
	t.Cleanup(func() { renameatExcl = was })
	var asked atomic.Int32
	renameatExcl = func(int, string, int, string) error {
		asked.Add(1)
		return unix.EINVAL
	}
	return &asked
}

// TestBatchRestore_AsksForTheKernelsRenameOnce pins the #2640 review's
// item 5: where the destination's filesystem has no rename that refuses to
// replace, as NFS and some FUSE filesystems don't, each publish asked for it
// again, and opened its directories to, before it looked with Lstat. A
// restore asks once, and then publishes by the Lstat and the rename alone.
// The files of one chunk are published one after another.
func TestBatchRestore_AsksForTheKernelsRenameOnce(t *testing.T) {
	asked := forceNoExclusiveRename(t)
	files := []file2615{
		{"d1/a.txt", []byte("cargoship-test 2640 a\n")},
		{"d2/b.txt", []byte("cargoship-test 2640 b\n")},
		{"d3/c.txt", []byte("cargoship-test 2640 c\n")},
	}
	m, client := fixture2615(t, "chunked", files)
	stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), paths2615(files), t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, int64(3), stats.Restored, "%v", stats.Errors)
	assert.Equal(t, int32(1), asked.Load(), "the kernel's rename is asked for once")
}
