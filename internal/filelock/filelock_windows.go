//go:build windows

package filelock

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

// removeHeld: an open file can't be removed here, so Remove removes the lock
// file once it released the lock.
const removeHeld = false

// openLock opens the lock file at path, for reading and writing and created
// when missing (write), or for reading only, sharing reads and writes as
// os.OpenFile does. FILE_FLAG_OPEN_REPARSE_POINT opens a reparse point at
// path (a symbolic link, a junction, a cloud file) itself rather than what it
// names, and one is refused (review round 2 of #1614): os.OpenFile follows
// it.
func openLock(path string, write bool) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	access, disposition := uint32(windows.GENERIC_READ), uint32(windows.OPEN_EXISTING)
	if write {
		access, disposition = windows.GENERIC_READ|windows.GENERIC_WRITE, windows.OPEN_ALWAYS
	}
	h, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, disposition,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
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
		return nil, fmt.Errorf("%s is a reparse point, %w", path, ErrNotRegular)
	}
	return os.NewFile(uintptr(h), path), nil
}

// lockRegion is the byte range LockFileEx locks: one byte at 4 GiB, past the
// record at the start of the file. A Windows lock is mandatory, so locking
// the bytes the record is in would stop a second holder from reading it.
// Locking past the end of a file is allowed.
func lockRegion() *windows.Overlapped { return &windows.Overlapped{OffsetHigh: 1} }

// lockFile takes an exclusive lock on f without waiting. A LockFileEx lock
// belongs to the handle, so a second open of the same file, in this process
// or another, is refused it.
func lockFile(f *os.File) error {
	err := windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, lockRegion())
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return errHeld
	}
	return err
}

// linkCount is the number of names (hard links) of the open file f.
func linkCount(f *os.File) (uint64, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return 0, err
	}
	return uint64(info.NumberOfLinks), nil
}

// sharedLockHeld reports whether another open handle holds the exclusive
// lock on f: whether a shared LockFileEx of its lock region, taken without
// waiting, is refused. One that is taken is released at once.
func sharedLockHeld(f *os.File) (bool, error) {
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, lockRegion())
	switch {
	case errors.Is(err, windows.ERROR_LOCK_VIOLATION):
		return true, nil
	case err != nil:
		return false, err
	}
	return false, unlockFile(f)
}

func unlockFile(f *os.File) error {
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, lockRegion())
}
