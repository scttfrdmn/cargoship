//go:build windows

package manifestcache

import (
	"fmt"
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

// openReparseSafe opens path with CreateFile, sharing reads and writes as
// os.OpenFile does. FILE_FLAG_OPEN_REPARSE_POINT opens a reparse point at
// path (a symbolic link, a junction) itself rather than what it names, and
// one is refused: os.OpenFile follows it. flags are more FILE_FLAG_ bits.
func openReparseSafe(path string, access, disposition, flags uint32) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	h, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, disposition, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT|flags, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		_ = windows.CloseHandle(h)
		return nil, &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = windows.CloseHandle(h)
		return nil, &fs.PathError{Op: "open", Path: path, Err: fmt.Errorf("a reparse point, which isn't followed")}
	}
	return os.NewFile(uintptr(h), path), nil
}

// openRecord opens the record at path for reading without following a
// reparse point there (#1639 round 4). The caller checks the open file is
// regular. FILE_FLAG_BACKUP_SEMANTICS opens a directory there too, as
// os.Open does, so it is refused as not a regular file rather than as
// access denied.
func openRecord(path string) (*os.File, error) {
	return openReparseSafe(path, windows.GENERIC_READ, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS)
}

// lockRegion is the byte range LockFileEx locks, as the fleet baseline lock
// does: one byte at 4 GiB, past anything the file holds.
func lockRegion() *windows.Overlapped { return &windows.Overlapped{OffsetHigh: 1} }

// lockRecord takes an exclusive lock on the lock file at path, created when
// missing, and waits for it: the LockFileEx lock the fleet baseline lock
// takes, held only around a record's read and write.
func lockRecord(path string) (*os.File, error) {
	f, err := openReparseSafe(path, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.OPEN_ALWAYS, 0)
	if err != nil {
		return nil, err
	}
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, lockRegion()); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// unlockRecord releases the lock lockRecord took, and closes its file.
func unlockRecord(f *os.File) error {
	err := windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, lockRegion())
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
