// Package fsync makes a file written under a temp name and renamed into place
// survive a power loss (#2959). Without the fsyncs a rename can reach the disk
// before the data does, so after a crash inside the filesystem's writeback
// window the file comes back zero-length or stale. Sync the temp file before
// the rename, then its directory after it, so the new name is on disk too.
package fsync

import (
	"errors"
	"os"
	"syscall"
)

// Ops are the two fsyncs of a temp-and-rename write. The zero value uses the
// operating system; a test sets File or Dir to watch or fail the calls.
type Ops struct {
	// File replaces SyncFile's (*os.File).Sync when set.
	File func(f *os.File) error
	// Dir replaces SyncDir's fsync of a directory when set.
	Dir func(dir string) error
}

// SyncFile flushes f, the temp file, to stable storage. Call it after the
// last write and before closing and renaming f; its error fails the write.
// A filesystem that can't sync a file at all has nothing to flush, so that
// is success (unsupported, #2960 review round 2): v0.55.0 made no sync, and
// a write it let through must not fail now.
func (o Ops) SyncFile(f *os.File) error {
	if err := o.SyncFileStrict(f); err != nil && !unsupported(err) {
		return err
	}
	return nil
}

// SyncFileStrict is SyncFile with no answer taken as success: any error
// syncing f fails the write. It is for the files v0.55.0 already synced
// that way, the fleet's config baseline and its list of unfinished uploads,
// so a filesystem that can't sync them still fails their write, as it did.
func (o Ops) SyncFileStrict(f *os.File) error {
	if o.File != nil {
		return o.File(f)
	}
	return f.Sync()
}

// SyncDir flushes dir, so a rename into it is on stable storage. Call it after
// the rename. It does nothing on Windows, which can't open a directory to
// sync it, and where NTFS journals the rename.
//
// Its error never fails the write, nor undoes what the caller holds in
// memory (#2960 review round 2): the file is already in place, and a write
// with no directory sync is what v0.55.0 made. A caller with a channel for
// warnings warns of it; any other drops it.
func (o Ops) SyncDir(dir string) error {
	if o.Dir != nil {
		return o.Dir(dir)
	}
	return syncDir(dir)
}

// unsupported reports whether err is a filesystem's answer that it can't
// sync, as some network and FUSE filesystems answer. On darwin EOPNOTSUPP
// (102) is not ENOTSUP (45), and SMB and FUSE mounts answer either, or ENOSYS.
// Windows has the four as invented values its calls don't return.
func unsupported(err error) bool {
	return errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOSYS)
}
