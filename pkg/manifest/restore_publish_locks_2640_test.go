package manifest

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBatchRestore_PublishesToDirectoriesInParallel pins the #2640 review's
// item 5. Without the kernel's rename that refuses to replace (on Windows,
// NFS and some FUSE filesystems), a publish looks with Lstat, then renames,
// holding a lock so that a pair of names its directory takes as one can't
// both pass the Lstat (#2615). The lock was the whole restore's, so on a
// network filesystem every publish waited for the one before it, across its
// round trips. Each directory has a lock of its own now, and publishes into
// different directories go on together.
func TestBatchRestore_PublishesToDirectoriesInParallel(t *testing.T) {
	forceNoExclusiveRename(t)
	files := []file2615{
		{"d1/a.txt", []byte("cargoship-test 2640 a\n")},
		{"d2/b.txt", []byte("cargoship-test 2640 b\n")},
	}
	var arrived atomic.Int32
	var waited atomic.Bool
	both := make(chan struct{})
	publishHeld = func(string) {
		if arrived.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-time.After(2 * time.Second):
			waited.Store(true)
		}
	}
	t.Cleanup(func() { publishHeld = nil })
	m, client := fixture2615(t, "direct", files)

	stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), paths2615(files), t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, int64(2), stats.Restored, "%v", stats.Errors)
	assert.False(t, waited.Load(), "a publish into one directory waited for one into another")
}

// TestBatchRestore_ADirectoryUnderTwoSpellingsHasOneLock guards the locks of
// the #2640 review's item 5: in a directory that ignores case, sub/D and
// sub/d are one directory, so a publish into each takes the same lock, and
// of sub/D/a.txt and sub/d/A.txt, which it takes as one name, the second is
// refused, not merged into the first. The two publishes are released
// together.
func TestBatchRestore_ADirectoryUnderTwoSpellingsHasOneLock(t *testing.T) {
	forceNoExclusiveRename(t)
	files := []file2615{
		{"sub/D/a.txt", []byte("cargoship-test 2640 lower-case a\n")},
		{"sub/d/A.txt", []byte("cargoship-test 2640 upper-case A, longer\n")},
	}
	for _, layout := range []string{"framed", "direct"} {
		t.Run(layout, func(t *testing.T) {
			dest, forced := foldingSubdir(t)
			m, client := fixture2615(t, layout, files)
			se := NewSelectiveExtractor(m, client, 0)
			if forced {
				keeps := func(*os.Root) (bool, error) { return false, nil }
				se.caseProbe, se.normProbe = keeps, keeps
			}
			var arrived atomic.Int32
			both := make(chan struct{})
			se.atWrite = func(*os.Root, string) error {
				if arrived.Add(1) == 2 {
					close(both)
				}
				select {
				case <-both:
				case <-time.After(500 * time.Millisecond):
				}
				return nil
			}

			stats, err := se.BatchRestore(restoreCtx(t), paths2615(files), dest)
			require.NoError(t, err)
			assert.Equal(t, int64(1), stats.Restored, "reasons: %v", stats.Errors)
			assert.Equal(t, int64(1), stats.Failed, "one of the two is refused, not merged into the other")
			subs, err := os.ReadDir(filepath.Join(dest, "sub"))
			require.NoError(t, err)
			require.Len(t, subs, 1, "one directory")
			entries, err := os.ReadDir(filepath.Join(dest, "sub", subs[0].Name()))
			require.NoError(t, err)
			assert.Len(t, entries, 1, "one file, and no temporary file left")
		})
	}
}
