package cmd

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/fsync"
)

// TestUnfinishedUploads_AnUnsupportedFileSyncStillFailsTheSave pins the
// list's file sync as v0.55.0 had it: any error syncing the temp file failed
// the save. #2960 let Ops.SyncFile take EINVAL, ENOTSUP, EOPNOTSUPP and ENOSYS
// as success, which the sites that made no sync needed; this list synced in
// v0.55.0, so a filesystem that can't sync it still fails the save, the list
// before it stays, and no temp file is left.
func TestUnfinishedUploads_AnUnsupportedFileSyncStillFailsTheSave(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EINVAL, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOSYS} {
		t.Run(errno.Error(), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "unfinished-uploads.json")
			a := unfinishedUpload{UploadID: "a", Bucket: "b", Prefix: "p", WriterID: "w1"}
			u := &unfinishedUploads{path: path, warn: func(string) {}}
			require.NoError(t, u.add(a))

			u.fsync = fsync.Ops{File: func(*os.File) error { return errno }}
			b := unfinishedUpload{UploadID: "b", Bucket: "b", Prefix: "p", WriterID: "w1"}
			assert.ErrorIs(t, u.add(b), errno)
			saved, _, err := loadUnfinishedUploadsAt(path)
			require.NoError(t, err)
			assert.True(t, saved.has(a), "the list before it stays")
			assert.False(t, saved.has(b))
			left, err := filepath.Glob(filepath.Join(dir, "*.tmp-*"))
			require.NoError(t, err)
			assert.Empty(t, left, "no temp file is left")
		})
	}
}
