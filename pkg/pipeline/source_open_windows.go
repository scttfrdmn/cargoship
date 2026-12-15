//go:build windows

package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/scttfrdmn/cargoship/internal/sourcefs"
)

// shareAll shares every access: the scan's handles, held while it walks the
// tree, don't stop another process renaming or removing what they are open
// on.
const shareAll = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE

// scanDir is a directory the scan holds open: a handle.
type scanDir = windows.Handle

// invalidScanDir is no directory: an open's result when it fails.
const invalidScanDir scanDir = windows.InvalidHandle

// openScanRoot opens the scan's root directory, by its path: a link there is
// followed, as openBelowRoot follows one (it is the source the user named).
func openScanRoot(path string) (scanDir, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	h, err := windows.CreateFile(p, windows.FILE_LIST_DIRECTORY|windows.FILE_READ_ATTRIBUTES, shareAll, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return windows.InvalidHandle, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return h, nil
}

// openScanDir opens directory name in parent, relative to parent's handle and
// without following a link, as openBelowRoot opens each directory on a path
// (#1732 review round 3). It is errNowLink when name is now a link (scanMode),
// and errNoLongerDir when it is now a file.
func openScanDir(parent scanDir, name string, _ *smbMounts) (scanDir, error) {
	h, err := openRelative(parent, name, windows.FILE_LIST_DIRECTORY|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_OPEN_FOR_BACKUP_INTENT, shareAll)
	if err != nil {
		return windows.InvalidHandle, &os.PathError{Op: "open", Path: name, Err: err}
	}
	mode, err := scanMode(h)
	switch {
	case err != nil:
		err = &os.PathError{Op: "stat", Path: name, Err: err}
	case mode&os.ModeSymlink != 0:
		err = errNowLink
	case !mode.IsDir():
		err = errNoLongerDir
	default:
		return h, nil
	}
	_ = windows.CloseHandle(h)
	return windows.InvalidHandle, err
}

// fileAttributeTagInfo is FILE_ATTRIBUTE_TAG_INFO.
type fileAttributeTagInfo struct {
	FileAttributes uint32
	ReparseTag     uint32
}

// scanMode is the type of the object h is open on, as the scan treats it
// (windowsScanMode).
func scanMode(h windows.Handle) (os.FileMode, error) {
	var info fileAttributeTagInfo
	if err := windows.GetFileInformationByHandleEx(h, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info))); err != nil {
		return 0, err
	}
	return windowsScanMode(info.FileAttributes, info.ReparseTag), nil
}

// identityFields is what a source file's identity is made of here, for a
// message.
const identityFields = "volume and file ID"

// smbMounts is the run's record of its SMB mounts (source_open_unix.go),
// which a Windows identity doesn't need: an SMB file ID is the server's. It
// holds the run's source root, open (#2273, heldRoot).
type smbMounts struct {
	root *sourcefs.Root // the run's source root (Pipeline.Run); nil for a stage built outside a run
}

// newSMBMounts returns a run's smbMounts.
func newSMBMounts() *smbMounts { return &smbMounts{} }

// entryIdentity is what the scan records of name in parent (scanStat): its
// identity (#1711 review: its volume serial number and file ID; Go's Lstat on
// Windows doesn't read the file ID), its type (scanMode), and its size and
// times (#1732 review round 4), as GetFileTimes gives them from Walk's Lstat.
// It opens name relative to parent's handle (#1732 review round 3), for its
// attributes only (no data access, so it breaks no oplock and leaves the
// access time), sharing every access, and without following a link. An NTFS
// file ID carries a sequence number, which changes when its MFT record is
// reused for another file, so it needs no birth time.
func entryIdentity(parent scanDir, name string, _ *smbMounts) (scanStat, error) {
	h, err := openRelative(parent, name, windows.FILE_READ_ATTRIBUTES, 0, shareAll)
	if err != nil {
		return scanStat{}, &os.PathError{Op: "open", Path: name, Err: err}
	}
	defer func() { _ = windows.CloseHandle(h) }()
	mode, err := scanMode(h)
	if err != nil {
		return scanStat{}, &os.PathError{Op: "stat", Path: name, Err: err}
	}
	id, err := handleIdentity(h)
	if err != nil {
		return scanStat{}, &os.PathError{Op: "stat", Path: name, Err: err}
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return scanStat{}, &os.PathError{Op: "stat", Path: name, Err: err}
	}
	return scanStat{
		id:    id,
		mode:  mode,
		size:  int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow),
		atime: time.Unix(0, info.LastAccessTime.Nanoseconds()),
		mtime: time.Unix(0, info.LastWriteTime.Nanoseconds()),
		ctime: time.Unix(0, info.CreationTime.Nanoseconds()),
	}, nil
}

// closeScanDir closes a directory openScanRoot or openScanDir opened.
func closeScanDir(d scanDir) { _ = windows.CloseHandle(d) }

// openedIdentity is the identity of the file f is open on, as entryIdentity
// gives the scan's.
func openedIdentity(f *os.File, _ *smbMounts) (string, error) {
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
//
// Linux's lease wait (openLeasedRetry) has no counterpart here, so ctx and
// wait go unused.
//
// #2273: the root is the run's, held open (m's heldRoot): a handle opened
// again on the directory the run opened, so a link swapped in on
// sourceDir's path since then isn't followed. That handle shares delete
// access: it is of the directory itself, which a rename of its path doesn't
// change. sourceDir is opened by its path only in a run that holds no root;
// one that holds its root refuses another sourceDir (#2273 review).
func openBelowRoot(_ context.Context, sourceDir, rel, fullPath string, _ bool, m *smbMounts) (*os.File, error) {
	var held []windows.Handle
	defer func() {
		for _, h := range held {
			_ = windows.CloseHandle(h)
		}
	}()

	r, err := m.heldRoot(sourceDir)
	if err != nil {
		return nil, err
	}
	var root windows.Handle
	if r != nil {
		root, err = r.Reopen()
	} else if root, err = openHandle(sourceDir, windows.FILE_LIST_DIRECTORY|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_FLAG_BACKUP_SEMANTICS); err != nil {
		err = &os.PathError{Op: "open", Path: sourceDir, Err: err}
	}
	if err != nil {
		// Can't anchor a root (e.g. sourceDir vanished): fail closed.
		return nil, fmt.Errorf("open source root %q: %w", sourceDir, err)
	}
	held = append(held, root)

	dir := root
	parts := strings.Split(rel, string(os.PathSeparator))
	for i, name := range parts[:len(parts)-1] {
		h, err := openRelative(dir, name, windows.FILE_LIST_DIRECTORY|windows.FILE_READ_ATTRIBUTES,
			windows.FILE_OPEN_FOR_BACKUP_INTENT, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
		if err != nil {
			return nil, &os.PathError{Op: "open", Path: fullPath, Err: err}
		}
		held = append(held, h)
		attrs, err := attributes(h)
		if err != nil {
			return nil, &os.PathError{Op: "stat", Path: fullPath, Err: err}
		}
		// #1732 review round 5: by the scan's rule, so a OneDrive folder is
		// read through, and a link isn't.
		var tag uint32
		if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			tag = reparseTagOf(h)
		}
		if err := windowsPathDir(fullPath, filepath.Join(parts[:i+1]...), attrs, tag); err != nil {
			return nil, err
		}
		dir = h
	}

	h, err := openRelative(dir, parts[len(parts)-1], windows.GENERIC_READ, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: fullPath, Err: err}
	}
	attrs, err := attributes(h)
	switch {
	case err != nil:
		_ = windows.CloseHandle(h)
		return nil, &os.PathError{Op: "stat", Path: fullPath, Err: err}
	case attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0:
		tag := reparseTagOf(h)
		_ = windows.CloseHandle(h)
		return nil, reparsePointError(fullPath, tag)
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
// handle, with access, NtCreateFile options and share, and without following
// a link in name (#1711 review). openBelowRoot shares read and write access
// but not delete access, as openHandle does. It opens for synchronous I/O, as
// CreateFile does.
func openRelative(dir windows.Handle, name string, access, options, share uint32) (windows.Handle, error) {
	objName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return windows.InvalidHandle, err
	}
	oa := windows.OBJECT_ATTRIBUTES{RootDirectory: dir, ObjectName: objName, Attributes: windows.OBJ_CASE_INSENSITIVE}
	oa.Length = uint32(unsafe.Sizeof(oa))
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&h, access|windows.SYNCHRONIZE, &oa, &iosb, nil, 0, share, windows.FILE_OPEN,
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

// reparseTagOf is the reparse tag of the reparse point h is open on, or 0 if
// it can't be read.
func reparseTagOf(h windows.Handle) uint32 {
	var info fileAttributeTagInfo
	if err := windows.GetFileInformationByHandleEx(h, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info))); err != nil {
		return 0
	}
	return info.ReparseTag
}

// attributes returns the file attributes of the object h is open on.
func attributes(h windows.Handle) (uint32, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return 0, err
	}
	return info.FileAttributes, nil
}
