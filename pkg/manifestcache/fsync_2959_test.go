package manifestcache

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/fsync"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// fsyncWrites2959 are the store's temp-and-rename writes, each with the path
// it renames into place.
func fsyncWrites2959() []struct {
	name string
	save func(s *Store) error
	path func(s *Store) string
} {
	k := testKey()
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	return []struct {
		name string
		save func(s *Store) error
		path func(s *Store) string
	}{
		{"entry", func(s *Store) error { return s.Save(k, testManifest(), "0.56.0") },
			func(s *Store) string { return filepath.Join(s.Dir(), k.filename()) }},
		{"pending", func(s *Store) error {
			sent := manifest.ObjectStamp{Key: "base/writers/w/uploads/v2/manifest.json.gz", Size: 512, ETag: `"0123"`}
			return s.SavePending(k, Pending{Base: "v1", Sent: sent}, testManifest())
		}, func(s *Store) string { return s.PendingPath(k) }},
		{"last scan", func(s *Store) error {
			return s.SaveLastScan(LastScan{Key: k, Files: 10, At: at, Anchor: 12, AnchorAt: at})
		}, func(s *Store) string { return s.LastScanPath(k) }},
		{"rewrites", func(s *Store) error {
			return s.SaveRewrites(k, []Rewrite{{UploadID: "v1", At: at, Objects: []string{"p/uploads/v1/a"}}})
		}, func(s *Store) string { return s.RewritesPath(k) }},
	}
}

// TestStore_WritesFsyncBeforeAndAfterTheRename pins #2959: each record was
// renamed into place with no fsync, so after a power loss inside the
// filesystem's writeback window it could come back zero-length. Load then
// refused the entry, and a write-only fleet writer uploaded its whole source
// again as a new dataset. Each write now syncs the temp file, written in
// full, before the rename, and the directory after it.
func TestStore_WritesFsyncBeforeAndAfterTheRename(t *testing.T) {
	for _, w := range fsyncWrites2959() {
		t.Run(w.name, func(t *testing.T) {
			s := newTestStore(t)
			final := w.path(s)
			var calls []string
			s.fsync = fsync.Ops{
				File: func(f *os.File) error {
					calls = append(calls, "file")
					fi, err := f.Stat()
					require.NoError(t, err)
					assert.Positive(t, fi.Size(), "the temp file is synced after it is written")
					assert.Equal(t, s.Dir(), filepath.Dir(f.Name()), "the temp file is beside the record")
					_, err = os.Stat(final)
					assert.ErrorIs(t, err, os.ErrNotExist, "the temp file is synced before the rename")
					return f.Sync()
				},
				Dir: func(dir string) error {
					calls = append(calls, "dir "+dir)
					_, err := os.Stat(final)
					assert.NoError(t, err, "the directory is synced after the rename")
					return nil
				},
			}
			require.NoError(t, w.save(s))
			assert.Equal(t, []string{"file", "dir " + s.Dir()}, calls)
		})
	}
}

// TestStore_AFailedFsyncFailsTheWrite pins #2959's error paths: a temp file
// that can't be synced isn't renamed into place, nor left behind. #2960
// review round 2: a directory that can't be synced once the record is
// renamed into place doesn't fail the write, as it did: the record is there,
// and v0.55.0 made no directory sync at all.
func TestStore_AFailedFsyncFailsTheWrite(t *testing.T) {
	boom := errors.New("injected fsync failure")
	for _, w := range fsyncWrites2959() {
		t.Run(w.name+": file", func(t *testing.T) {
			s := newTestStore(t)
			s.fsync = fsync.Ops{File: func(*os.File) error { return boom }}
			require.ErrorIs(t, w.save(s), boom)
			_, err := os.Stat(w.path(s))
			assert.ErrorIs(t, err, os.ErrNotExist, "a temp file that wasn't synced isn't renamed into place")
			leftovers, err := filepath.Glob(filepath.Join(s.Dir(), "*.tmp"))
			require.NoError(t, err)
			assert.Empty(t, leftovers, "nor left behind")
		})
		t.Run(w.name+": dir", func(t *testing.T) {
			s := newTestStore(t)
			s.fsync = fsync.Ops{Dir: func(string) error { return boom }}
			require.NoError(t, w.save(s), "a directory sync that fails after the rename doesn't fail the write")
			_, err := os.Stat(w.path(s))
			assert.NoError(t, err, "the record is in place")
		})
	}
}

// TestAdopt_ADirectorySyncFailureAfterTheRenameStillMoves pins #2960 review
// round 2, item 3: once the entry was installed under the new key, a
// directory sync that failed made install return an error, so Adopt returned
// (false, err) and left the entry under the old key too: two entries for one
// dataset. The move completes now.
func TestAdopt_ADirectorySyncFailureAfterTheRenameStillMoves(t *testing.T) {
	s := newTestStore(t)
	from, to := keysAsWrittenAndAbsolute()
	writeRawEntry(t, s, from, func(e *Entry) { e.Chain = []string{e.UploadID} })
	s.fsync = fsync.Ops{Dir: func(string) error { return errors.New("injected fsync failure") }}

	moved, err := s.Adopt(from, to)
	assert.NoError(t, err)
	assert.True(t, moved)
	_, err = os.Stat(filepath.Join(s.Dir(), from.filename()))
	assert.ErrorIs(t, err, os.ErrNotExist, "the entry is moved, not left under the old key too")
	_, err = s.Load(to, 0)
	assert.NoError(t, err)
}

// TestStore_AnUnsupportedFileSyncIsNoFailure pins #2960 review round 2 for
// the store: on a filesystem that can't fsync a file at all, each write
// failed, where v0.55.0's, with no sync, went ahead. Such an answer is
// success now, and the record is in place; an EIO still fails the write and
// leaves no temp file.
func TestStore_AnUnsupportedFileSyncIsNoFailure(t *testing.T) {
	for _, w := range fsyncWrites2959() {
		for _, errno := range []syscall.Errno{syscall.EINVAL, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOSYS} {
			t.Run(fmt.Sprintf("%s: %v", w.name, errno), func(t *testing.T) {
				s := newTestStore(t)
				s.fsync = fsync.Ops{File: func(*os.File) error { return errno }}
				require.NoError(t, w.save(s))
				fi, err := os.Stat(w.path(s))
				require.NoError(t, err, "the record is in place")
				assert.Positive(t, fi.Size())
			})
		}
		t.Run(w.name+": EIO", func(t *testing.T) {
			s := newTestStore(t)
			s.fsync = fsync.Ops{File: func(*os.File) error { return syscall.EIO }}
			require.ErrorIs(t, w.save(s), syscall.EIO)
			_, err := os.Stat(w.path(s))
			assert.ErrorIs(t, err, os.ErrNotExist)
			leftovers, err := filepath.Glob(filepath.Join(s.Dir(), "*.tmp"))
			require.NoError(t, err)
			assert.Empty(t, leftovers)
		})
	}
}
