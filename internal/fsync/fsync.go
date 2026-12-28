// Package fsync makes a file written under a temp name and renamed into place
// survive a power loss (#2959). Without the fsyncs a rename can reach the disk
// before the data does, so after a crash inside the filesystem's writeback
// window the file comes back zero-length or stale. Sync the temp file before
// the rename, then its directory after it, so the new name is on disk too.
package fsync

import "os"

// Ops are the two fsyncs of a temp-and-rename write. The zero value uses the
// operating system; a test sets File or Dir to watch or fail the calls.
type Ops struct {
	// File replaces SyncFile's (*os.File).Sync when set.
	File func(f *os.File) error
	// Dir replaces SyncDir's fsync of a directory when set.
	Dir func(dir string) error
}

// SyncFile flushes f, the temp file, to stable storage. Call it after the
// last write and before closing and renaming f.
func (o Ops) SyncFile(f *os.File) error {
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
