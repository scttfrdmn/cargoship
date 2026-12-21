//go:build linux || darwin

package manifest

import (
	"io/fs"
	"os"
	"strings"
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
			assertRenameNoReplace(t, &publishes{publishHooks: publishHooks{
				renameat: func(int, string, int, string) error { return errno },
			}})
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
	nfs := publishHooks{renameat: func(int, string, int, string) error { return unix.EINVAL }}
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
				assertNoMerge2615(t, layout, policy, together, nfs)
			})
		}
	}
}

// forceNoExclusiveRename makes the kernel's rename that refuses to replace
// answer EINVAL to se's publishes, as NFS's does, and returns how many
// times it was asked.
func forceNoExclusiveRename(se *SelectiveExtractor) *atomic.Int32 {
	var asked atomic.Int32
	se.publish.renameat = func(int, string, int, string) error {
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
	files := []file2615{
		{"d1/a.txt", []byte("cargoship-test 2640 a\n")},
		{"d2/b.txt", []byte("cargoship-test 2640 b\n")},
		{"d3/c.txt", []byte("cargoship-test 2640 c\n")},
	}
	m, client := fixture2615(t, "chunked", files)
	se := NewSelectiveExtractor(m, client, 0)
	asked := forceNoExclusiveRename(se)
	stats, err := se.BatchRestore(restoreCtx(t), paths2615(files), t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, int64(3), stats.Restored, "%v", stats.Errors)
	assert.Equal(t, int32(1), asked.Load(), "the kernel's rename is asked for once")
}

// TestRenameNoReplace_RecordsTheAnswerByDevice pins the #2640 review's
// second round, item 2. Where the kernel or the filesystem answered that it
// has no rename that refuses to replace, a restore recorded it for its whole
// destination, so one directory there on an NFS mount, or one EPERM, turned
// that rename off for every directory of it. It is recorded by the
// filesystem that answered now (device), and others still ask.
func TestRenameNoReplace_RecordsTheAnswerByDevice(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	nfs, local := device{id: 1, known: true}, device{id: 2, known: true}
	var asked atomic.Int32
	p := &publishes{publishHooks: publishHooks{renameat: func(fromDir int, from string, toDir int, to string) error {
		asked.Add(1)
		if strings.HasPrefix(to, "nfs-") {
			return unix.EINVAL
		}
		return renameatExcl(fromDir, from, toDir, to)
	}}}
	publish := func(dev device, name string) {
		t.Helper()
		tmp := restoreTempPrefix + name + ".tmp"
		require.NoError(t, root.WriteFile(tmp, []byte(name), 0o600))
		require.NoError(t, renameNoReplace(root, p, dev, tmp, name))
	}

	publish(nfs, "nfs-a.txt")
	assert.Equal(t, int32(1), asked.Load())
	publish(local, "local-b.txt")
	assert.Equal(t, int32(2), asked.Load(), "another filesystem is asked")
	publish(nfs, "nfs-c.txt")
	publish(local, "local-d.txt")
	assert.Equal(t, int32(3), asked.Load(), "the one that answered isn't asked again, and the other is")
}

// TestRenameNoReplace_AnEPERMIsRecordedOnceTheRenameWorks is item 2's EPERM:
// the kernel's rename answers EPERM under a seccomp filter that doesn't know
// it, and in a directory that refuses the rename itself, as a sticky or an
// immutable one does. It is taken for the former, and recorded, only once
// the rename that replaces works there. Until then each publish asks, and
// one whose rename fails fails with the rename's error.
func TestRenameNoReplace_AnEPERMIsRecordedOnceTheRenameWorks(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	dev := device{id: 1, known: true}
	var asked atomic.Int32
	p := &publishes{publishHooks: publishHooks{renameat: func(int, string, int, string) error {
		asked.Add(1)
		return unix.EPERM
	}}}

	err = renameNoReplace(root, p, dev, restoreTempPrefix+"gone.tmp", "a.txt")
	require.Error(t, err, "the rename fails: its temporary file isn't there")
	assert.ErrorIs(t, err, fs.ErrNotExist, "with the rename's error")
	require.NoError(t, root.WriteFile(restoreTempPrefix+"b.tmp", []byte("b"), 0o600))
	require.NoError(t, renameNoReplace(root, p, dev, restoreTempPrefix+"b.tmp", "b.txt"))
	assert.Equal(t, int32(2), asked.Load(), "a failed rename records nothing")
	require.NoError(t, root.WriteFile(restoreTempPrefix+"c.tmp", []byte("c"), 0o600))
	require.NoError(t, renameNoReplace(root, p, dev, restoreTempPrefix+"c.tmp", "c.txt"))
	assert.Equal(t, int32(2), asked.Load(), "one that worked records the EPERM")
}
