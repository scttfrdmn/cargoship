//go:build windows

package pipeline

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// scanIdentity is the identity of the file the scan found at path (#1711
// review): its volume serial number and file ID. Go's Lstat on Windows
// doesn't read the file ID, so this opens path once more, for its attributes
// only (no data access, so it breaks no oplock and leaves the access time),
// sharing every access, and without following a link. "" if it can't.
func scanIdentity(path string, _ os.FileInfo) string {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return ""
	}
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return ""
	}
	defer func() { _ = windows.CloseHandle(h) }()
	id, err := handleIdentity(h)
	if err != nil {
		return ""
	}
	return id
}

// openedIdentity is the identity of the file f is open on, as scanIdentity
// gives it.
func openedIdentity(f *os.File) (string, error) {
	return handleIdentity(windows.Handle(f.Fd()))
}

// fileIDInfo is FILE_ID_INFO: a volume serial number and a 128-bit file ID,
// which identifies a file on ReFS too, where the 64-bit file index of
// BY_HANDLE_FILE_INFORMATION may not.
type fileIDInfo struct {
	VolumeSerialNumber uint64
	FileID             [16]byte
}

// handleIdentity is the volume serial number and file ID of the file h is
// open on: FILE_ID_INFO's, or, where the file system doesn't give it,
// BY_HANDLE_FILE_INFORMATION's.
func handleIdentity(h windows.Handle) (string, error) {
	var id fileIDInfo
	if err := windows.GetFileInformationByHandleEx(h, windows.FileIdInfo, (*byte)(unsafe.Pointer(&id)),
		uint32(unsafe.Sizeof(id))); err == nil {
		return fmt.Sprintf("%x:%x", id.VolumeSerialNumber, id.FileID), nil
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x:%x%08x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow), nil
}

// openBelowRoot opens rel, a cleaned path relative to sourceDir, for reading,
// following no link below the root (#1711).
//
// The root and every directory below it on the path are opened as handles that
// don't share delete access, so while they are held none of them can be
// renamed, removed or replaced by a link. Each one below the root is opened
// with FILE_OPEN_REPARSE_POINT, which opens a link itself rather than its
// target, and is refused if it is a reparse point (a symbolic link, a
// junction, a mount point). The file is opened the same way and must be a
// regular file. The handles are held until the file is open.
//
// #1711 review: each one below the root is opened relative to the handle of
// the directory above it (NtCreateFile with RootDirectory), not by a path
// parsed again from the root. A held directory can't be renamed, but it can
// be emptied and made a junction, and a path through it then followed the
// junction. A link in sourceDir, the source the user named, is followed once,
// when the root is opened.
func openBelowRoot(sourceDir, rel, fullPath string) (*os.File, error) {
	var held []windows.Handle
	defer func() {
		for _, h := range held {
			_ = windows.CloseHandle(h)
		}
	}()

	root, err := openHandle(sourceDir, windows.FILE_LIST_DIRECTORY|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		// Can't anchor a root (e.g. sourceDir vanished): fail closed.
		return nil, fmt.Errorf("open source root %q: %w", sourceDir, &os.PathError{Op: "open", Path: sourceDir, Err: err})
	}
	held = append(held, root)

	dir := root
	parts := strings.Split(rel, string(os.PathSeparator))
	for i, name := range parts[:len(parts)-1] {
		h, err := openRelative(dir, name, windows.FILE_LIST_DIRECTORY|windows.FILE_READ_ATTRIBUTES,
			windows.FILE_OPEN_FOR_BACKUP_INTENT)
		if err != nil {
			return nil, &os.PathError{Op: "open", Path: fullPath, Err: err}
		}
		held = append(held, h)
		attrs, err := attributes(h)
		if err != nil {
			return nil, &os.PathError{Op: "stat", Path: fullPath, Err: err}
		}
		component := filepath.Join(parts[:i+1]...)
		if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return nil, linkOnPathError(fullPath, component)
		}
		if attrs&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
			return nil, fmt.Errorf("refusing to read %q: %s on its path is no longer a directory", fullPath, component)
		}
		dir = h
	}

	h, err := openRelative(dir, parts[len(parts)-1], windows.GENERIC_READ, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: err}
	}
	attrs, err := attributes(h)
	switch {
	case err != nil:
		_ = windows.CloseHandle(h)
		return nil, &os.PathError{Op: "stat", Path: fullPath, Err: err}
	case attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0:
		_ = windows.CloseHandle(h)
		return nil, linkOnPathError(fullPath, "")
	case attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0:
		_ = windows.CloseHandle(h)
		return nil, notRegularFile(fullPath, os.ModeDir)
	}
	f := os.NewFile(uintptr(h), fullPath)
	return f, ensureRegularFile(f, fullPath)
}

// openHandle opens path with access and flags, sharing read and write access
// but not delete access, so the object can't be renamed or removed while the
// handle is held.
func openHandle(path string, access, flags uint32) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(p, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil,
		windows.OPEN_EXISTING, flags, 0)
}

// openRelative opens name in the directory dir is open on, relative to dir's
// handle, with access and NtCreateFile options, and without following a link
// in name (#1711 review). It shares read and write access but not delete
// access, as openHandle does, and opens for synchronous I/O, as CreateFile
// does.
func openRelative(dir windows.Handle, name string, access, options uint32) (windows.Handle, error) {
	objName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return windows.InvalidHandle, err
	}
	oa := windows.OBJECT_ATTRIBUTES{RootDirectory: dir, ObjectName: objName, Attributes: windows.OBJ_CASE_INSENSITIVE}
	oa.Length = uint32(unsafe.Sizeof(oa))
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&h, access|windows.SYNCHRONIZE, &oa, &iosb, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.FILE_OPEN,
		options|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	var status windows.NTStatus
	if errors.As(err, &status) {
		return windows.InvalidHandle, status.Errno() // a Win32 error, so os.IsNotExist and the like hold
	}
	if err != nil {
		return windows.InvalidHandle, err
	}
	return h, nil
}

// attributes returns the file attributes of the object h is open on.
func attributes(h windows.Handle) (uint32, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return 0, err
	}
	return info.FileAttributes, nil
}
