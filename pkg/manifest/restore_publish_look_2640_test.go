package manifest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errStale2640 is what a look at a name fails with on a network filesystem
// whose handle to the directory went stale, or timed out.
var errStale2640 = errors.New("cargoship-test 2640: stale file handle")

// staleWhereThere is a publish's look (publishHooks.lstat) that fails with
// errStale2640 where something is at the name, as an NFS or SMB mount's can,
// and finds what the destination holds elsewhere.
func staleWhereThere(root *os.Root, name string) (fs.FileInfo, error) {
	fi, err := root.Lstat(name)
	if err == nil {
		return nil, &fs.PathError{Op: "lstat", Path: name, Err: errStale2640}
	}
	return fi, err
}

// TestRenameNoReplace_ALookThatFailsRenamesNothing pins the #2640 review's
// second round, item 1. Without the kernel's rename that refuses to replace,
// a publish looks at the name with Lstat, then renames. It took any failure
// of the look for nothing there, and renamed, replacing what was there: on
// NFS or SMB, an ESTALE, an EIO or a timeout while sub/A.txt was there
// merged sub/a.txt into it again (#2615). Only a look that finds nothing
// renames now, and any other failure is the file's.
func TestRenameNoReplace_ALookThatFailsRenamesNothing(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	require.NoError(t, root.Mkdir("sub", 0o755))
	require.NoError(t, root.WriteFile("sub/x.txt", []byte("there\n"), 0o644))
	const tmp = "sub/" + restoreTempPrefix + "0123456789abcdef01234567.tmp"
	require.NoError(t, root.WriteFile(tmp, []byte("restored\n"), 0o600))
	p := &publishes{publishHooks: publishHooks{
		renameat: func(int, string, int, string) error { return syscall.EINVAL }, // as NFS answers
		lstat:    staleWhereThere,
	}}

	err = renameNoReplace(root, p, device{}, tmp, "sub/x.txt")
	require.Error(t, err)
	assert.ErrorIs(t, err, errStale2640, "the look's failure is the publish's")
	got, err := root.ReadFile("sub/x.txt")
	require.NoError(t, err)
	assert.Equal(t, "there\n", string(got), "what is there is left")
	got, err = root.ReadFile(tmp)
	require.NoError(t, err)
	assert.Equal(t, "restored\n", string(got), "and so is the file")

	require.NoError(t, renameNoReplace(root, p, device{}, tmp, "sub/y.txt"), "a look that finds nothing renames")
	got, err = root.ReadFile("sub/y.txt")
	require.NoError(t, err)
	assert.Equal(t, "restored\n", string(got))
}

// TestBatchRestore_ALookThatFailsFailsTheFile is item 1 in a restore: the
// file whose look failed fails with that reason, its temporary file is
// removed, and what is at its name is left. The review's third round, item
// 2: it fails alone, as a refusal does, and the files after it in its chunk
// are restored. It failed as a publish whose rename fails does, so one
// ESTALE or timeout on the third file of a chunk of a thousand failed the
// rest of the chunk too.
func TestBatchRestore_ALookThatFailsFailsTheFile(t *testing.T) {
	files := []file2615{
		{"sub/b.txt", []byte("cargoship-test 2640 b\n")},
		{"sub/A.txt", []byte("cargoship-test 2640 upper-case A\n")},
		{"sub/c.txt", []byte("cargoship-test 2640 c\n")},
		{"sub/d.txt", []byte("cargoship-test 2640 d\n")},
	}
	for _, layout := range []string{"chunked", "framed", "direct"} {
		t.Run(layout, func(t *testing.T) {
			m, client := fixture2615(t, layout, files)
			se := NewSelectiveExtractor(m, client, 0)
			forceNoExclusiveRename(se)
			dest := t.TempDir()
			var once sync.Once
			se.publish.lstat = func(root *os.Root, name string) (fs.FileInfo, error) {
				if name != "sub/A.txt" {
					return root.Lstat(name)
				}
				// Something is written at the name as the restore runs, and
				// the look at it fails.
				once.Do(func() {
					assert.NoError(t, root.WriteFile(name, []byte("cargoship-test 2640: there since\n"), 0o644))
				})
				return staleWhereThere(root, name)
			}

			stats, err := se.BatchRestore(restoreCtx(t), paths2615(files), dest)
			require.NoError(t, err)
			assert.Equal(t, int64(3), stats.Restored, "the others are restored; reasons: %v", stats.Errors)
			assert.Equal(t, int64(1), stats.Failed)
			require.Len(t, stats.Errors, 1)
			assert.Contains(t, stats.Errors[0], "sub/A.txt")
			assert.Contains(t, stats.Errors[0], errStale2640.Error())
			got, err := os.ReadFile(filepath.Join(dest, "sub", "A.txt"))
			require.NoError(t, err)
			assert.Equal(t, "cargoship-test 2640: there since\n", string(got), "what is there is left")
			for _, f := range []file2615{files[0], files[2], files[3]} {
				got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(f.path)))
				require.NoError(t, err)
				assert.Equal(t, string(f.content), string(got), "%s is restored", f.path)
			}
			entries, err := os.ReadDir(filepath.Join(dest, "sub"))
			require.NoError(t, err)
			for _, e := range entries {
				assert.False(t, strings.HasPrefix(e.Name(), restoreTempPrefix), "no temporary file is left: %s", e.Name())
			}
		})
	}
}

// TestBatchRestore_LetsGoOfItsPublishes pins the #2640 review's second
// round, item 3. What a restore's publishes share was kept by the extractor
// for its life, a long `cargoship shell` session's, with a lock for each
// directory a restore published into. A restore lets go of it as it
// returns, and its locks are a fixed set, whatever the directories.
func TestBatchRestore_LetsGoOfItsPublishes(t *testing.T) {
	var files []file2615
	for i := range 20 {
		files = append(files, file2615{fmt.Sprintf("d%02d/f.txt", i), []byte(fmt.Sprintf("cargoship-test 2640 %d\n", i))})
	}
	m, client := fixture2615(t, "chunked", files)
	se := NewSelectiveExtractor(m, client, 0)
	forceNoExclusiveRename(se)
	stats, err := se.BatchRestore(restoreCtx(t), paths2615(files), t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, int64(len(files)), stats.Restored, "%v", stats.Errors)
	se.pubsMu.Lock()
	held := len(se.pubs)
	se.pubsMu.Unlock()
	assert.Zero(t, held, "nothing is kept once the restore returns")

	p := &publishes{}
	locks := map[*sync.Mutex]bool{}
	for i := range 10 * publishStripes {
		locks[p.dirLock(fmt.Sprintf("d%d", i))] = true
	}
	assert.LessOrEqual(t, len(locks), publishStripes, "the locks are a fixed set")
}
