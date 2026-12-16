//go:build windows

package sourcefs

import (
	"errors"
	"io/fs"
	"os"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Handle is a directory's handle.
type Handle = windows.Handle

// invalidHandle is the Handle of no directory.
const invalidHandle = windows.InvalidHandle

// pathMax is the longest path, less one, Windows reads through a path:
// 32,767 UTF-16 code units, which package os reaches with the \\?\ prefix.
const pathMax = 32767

// pathLen is the length of path that pathMax bounds: its UTF-16 code units,
// as Windows counts them (#2273 review, round 2). The bytes of its UTF-8
// cut a path of characters outside ASCII short at about a third of that.
func pathLen(path string) int {
	n := 0
	for _, r := range path {
		n += max(utf16.RuneLen(r), 1)
	}
	return n
}

// errNameTooLong is a walk's error for a path pathMax long or longer.
var errNameTooLong error = windows.ERROR_FILENAME_EXCED_RANGE

// shareAll shares every access, as the scan's handles do: a held root
// doesn't stop another process renaming or removing what it is open on.
const shareAll = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE

// dirAccess is what a directory is opened for: listing it, and its
// attributes.
const dirAccess = windows.FILE_LIST_DIRECTORY | windows.FILE_READ_ATTRIBUTES

// openRoot opens the directory at path, following a link at path. Anything
// else is refused, as O_DIRECTORY refuses it on Unix (#2273 review):
// FILE_FLAG_BACKUP_SEMANTICS opens a file too.
func openRoot(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	h, err := windows.CreateFile(p, dirAccess, shareAll, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(h), path)
	if fi, err := f.Stat(); err != nil || !fi.IsDir() {
		_ = f.Close()
		if err == nil {
			err = errNotDir
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return f, nil
}

// reopen opens the directory dir is open on again, relative to its handle
// with an empty name, which opens the object itself, whatever its path names
// now (as package os reopens a file it has opened).
func reopen(dir *os.File) (Handle, error) {
	h, err := withHandle(dir, func(d windows.Handle) (windows.Handle, error) {
		return ntOpen(d, "", dirAccess, windows.FILE_DIRECTORY_FILE|windows.FILE_OPEN_FOR_BACKUP_INTENT)
	})
	if err != nil {
		return invalidHandle, &os.PathError{Op: "open", Path: dir.Name(), Err: err}
	}
	return h, nil
}

// reopenDir is reopen, as a file.
func reopenDir(dir *os.File) (*os.File, error) {
	h, err := reopen(dir)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), dir.Name()), nil
}

// errNotADirectory is openDirAt's error for a name that is a link now, or
// something else than a directory.
var errNotADirectory = errors.New("no longer a directory")

// openDirAt opens directory name in the directory parent is open on,
// relative to its handle and without following a link, as path. A link
// (a symbolic link, a junction, a mount point) is opened itself, and
// refused.
func openDirAt(parent *os.File, name, path string) (*os.File, error) {
	h, err := withHandle(parent, func(d windows.Handle) (windows.Handle, error) {
		return ntOpen(d, name, dirAccess, windows.FILE_DIRECTORY_FILE|windows.FILE_OPEN_FOR_BACKUP_INTENT)
	})
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(h), path)
	if fi, err := f.Stat(); err != nil || !fi.IsDir() {
		_ = f.Close()
		if err == nil {
			err = errNotADirectory
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return f, nil
}

// lstatAt is the lstat of name in the directory dir is open on, as path: the
// stat of name opened relative to dir's handle for its attributes, with
// FILE_OPEN_REPARSE_POINT, so a link is the link, as os.Lstat gives it.
func lstatAt(dir *os.File, name, path string) (fs.FileInfo, error) {
	h, err := withHandle(dir, func(d windows.Handle) (windows.Handle, error) {
		return ntOpen(d, name, windows.FILE_READ_ATTRIBUTES, windows.FILE_OPEN_FOR_BACKUP_INTENT)
	})
	if err != nil {
		return nil, &os.PathError{Op: "lstat", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(h), path)
	defer func() { _ = f.Close() }()
	return f.Stat()
}

// withHandle calls fn with dir's handle, which stays open while fn runs.
func withHandle(dir *os.File, fn func(windows.Handle) (windows.Handle, error)) (windows.Handle, error) {
	rc, err := dir.SyscallConn()
	if err != nil {
		return invalidHandle, err
	}
	h := invalidHandle
	var fnErr error
	if err := rc.Control(func(d uintptr) { h, fnErr = fn(windows.Handle(d)) }); err != nil {
		return invalidHandle, err
	}
	return h, fnErr
}

// ntOpen opens name relative to the directory dir is open on (NtCreateFile
// with RootDirectory), for access with NtCreateFile options, sharing every
// access, without following a link in name (FILE_OPEN_REPARSE_POINT), for
// synchronous I/O, as CreateFile opens. An empty name opens dir's object
// itself.
func ntOpen(dir windows.Handle, name string, access, options uint32) (windows.Handle, error) {
	objName := &windows.NTUnicodeString{}
	if name != "" {
		var err error
		if objName, err = windows.NewNTUnicodeString(name); err != nil {
			return invalidHandle, err
		}
	}
	oa := windows.OBJECT_ATTRIBUTES{RootDirectory: dir, ObjectName: objName, Attributes: windows.OBJ_CASE_INSENSITIVE}
	oa.Length = uint32(unsafe.Sizeof(oa))
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	err := windows.NtCreateFile(&h, access|windows.SYNCHRONIZE, &oa, &iosb, nil, 0, shareAll, windows.FILE_OPEN,
		options|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	var status windows.NTStatus
	if errors.As(err, &status) {
		return invalidHandle, status.Errno() // a Win32 error, so os.IsNotExist and the like hold
	}
	if err != nil {
		return invalidHandle, err
	}
	return h, nil
}

// SameFile reports whether a and b, each an lstat of this package's (a
// walk's, Dir.Lstat) or of package os, are of one file: os.SameFile, as
// each is a stat of a handle.
func SameFile(a, b fs.FileInfo) bool { return os.SameFile(a, b) }
