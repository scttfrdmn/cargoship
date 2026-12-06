//go:build windows

package pipeline

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// openBelowRoot opens rel, a cleaned path relative to sourceDir, for reading,
// following no link below the root (#1711).
//
// The root and every directory below it on the path are opened as handles that
// don't share delete access, so while they are held none of them can be
// renamed, removed or replaced by a link. Each one below the root is opened
// with FILE_FLAG_OPEN_REPARSE_POINT, which opens a link itself rather than its
// target, and is refused if it is a reparse point (a symbolic link, a
// junction, a mount point). The path below the root is opened from the root's
// final path, so a link in sourceDir, the source the user named, is resolved
// once. The file is opened the same way and must be a regular file. The
// handles are held until the file is open.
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
	cur, err := finalPath(root)
	if err != nil {
		return nil, fmt.Errorf("open source root %q: %w", sourceDir, &os.PathError{Op: "open", Path: sourceDir, Err: err})
	}
	cur = strings.TrimRight(cur, `\`)

	parts := strings.Split(rel, string(os.PathSeparator))
	for i, name := range parts[:len(parts)-1] {
		cur += `\` + name
		h, err := openHandle(cur, windows.FILE_LIST_DIRECTORY|windows.FILE_READ_ATTRIBUTES,
			windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT)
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
	}

	h, err := openHandle(cur+`\`+parts[len(parts)-1], windows.GENERIC_READ, windows.FILE_FLAG_OPEN_REPARSE_POINT)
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

// attributes returns the file attributes of the object h is open on.
func attributes(h windows.Handle) (uint32, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return 0, err
	}
	return info.FileAttributes, nil
}

// finalPath returns the path of the object h is open on, with every link in
// it resolved, in the \\?\ form, which takes paths of any length.
func finalPath(h windows.Handle) (string, error) {
	buf := make([]uint16, windows.MAX_PATH)
	for {
		// Flags 0: FILE_NAME_NORMALIZED, VOLUME_NAME_DOS.
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0) //nolint:gosec // G115: a buffer length
		if err != nil {
			return "", err
		}
		if int(n) < len(buf) {
			return windows.UTF16ToString(buf[:n]), nil
		}
		buf = make([]uint16, n)
	}
}
