//go:build unix

package pipeline

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/scttfrdmn/cargoship/internal/noatime"
)

// openBelowRoot opens rel, a cleaned path relative to sourceDir, for reading,
// one component at a time (#1711): each directory with openat(O_DIRECTORY |
// O_NOFOLLOW) relative to the one above it, and the file with openat(O_NOFOLLOW).
// No link below the root is followed, however the tree changes during the
// walk: each step opens what its parent's descriptor holds, never a path
// resolved again. A link in any component is refused, naming it.
//
// The file is checked with fstatat before the open, and anything but a
// regular file is refused unopened (#1010: opening a FIFO blocks until a
// writer appears, and a device can act on an open). It is opened O_NONBLOCK, so
// one swapped in after the check doesn't block either, and ensureRegularFile
// refuses it.
func openBelowRoot(sourceDir, rel, fullPath string) (*os.File, error) {
	dir, err := openatRetry(unix.AT_FDCWD, sourceDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC)
	if err != nil {
		// Can't anchor a root (e.g. sourceDir vanished): fail closed.
		return nil, fmt.Errorf("open source root %q: %w", sourceDir, &os.PathError{Op: "open", Path: sourceDir, Err: err})
	}
	defer func() { _ = unix.Close(dir) }()

	parts := strings.Split(rel, string(os.PathSeparator))
	for i, name := range parts[:len(parts)-1] {
		next, err := openatRetry(dir, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC)
		if err != nil {
			return nil, componentError(dir, name, fullPath, filepath.Join(parts[:i+1]...), err)
		}
		_ = unix.Close(dir)
		dir = next
	}

	leaf := parts[len(parts)-1]
	var st unix.Stat_t
	if err := ignoringEINTR(func() error { return unix.Fstatat(dir, leaf, &st, unix.AT_SYMLINK_NOFOLLOW) }); err != nil {
		return nil, &os.PathError{Op: "fstatat", Path: fullPath, Err: err}
	}
	if mode := modeType(uint32(st.Mode)); mode&os.ModeSymlink != 0 { //nolint:gosec // G115: a mode is 16 or 32 bits
		return nil, linkOnPathError(fullPath, "")
	} else if !mode.IsRegular() {
		return nil, notRegularFile(fullPath, mode)
	}

	f, err := noatime.OpenWith(func(flag int) (*os.File, error) {
		fd, err := openatRetry(dir, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC|flag)
		if err != nil {
			return nil, err // as it is, so noatime can tell a refused flag
		}
		if err := unix.SetNonblock(fd, false); err != nil {
			_ = unix.Close(fd)
			return nil, err
		}
		return os.NewFile(uintptr(fd), fullPath), nil
	})
	if err != nil {
		return nil, componentError(dir, leaf, fullPath, "", err)
	}
	return f, ensureRegularFile(f, fullPath)
}

// componentError is the error of an openat of name in dir that failed with
// err: a refusal of a link when name is one now (O_NOFOLLOW fails with ELOOP,
// or EMLINK on FreeBSD), otherwise err as a *os.PathError for fullPath, so a
// file gone since the scan is still os.ErrNotExist. component is name's path
// relative to the source root, or "" for the file itself.
func componentError(dir int, name, fullPath, component string, err error) error {
	var st unix.Stat_t
	if ignoringEINTR(func() error { return unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW) }) == nil &&
		st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return linkOnPathError(fullPath, component)
	}
	if component != "" && errors.Is(err, unix.ENOTDIR) {
		return fmt.Errorf("refusing to read %q: %s on its path is no longer a directory: %w", fullPath, component,
			&os.PathError{Op: "openat", Path: fullPath, Err: err})
	}
	return &os.PathError{Op: "openat", Path: fullPath, Err: err}
}

// openatRetry is unix.Openat, retried on EINTR as package os retries its opens.
func openatRetry(dir int, name string, flags int) (int, error) {
	for {
		fd, err := unix.Openat(dir, name, flags, 0)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

// ignoringEINTR calls fn until it returns an error other than EINTR.
func ignoringEINTR(fn func() error) error {
	for {
		if err := fn(); !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

// modeType is the os.FileMode type bits of a stat mode.
func modeType(mode uint32) os.FileMode {
	switch mode & unix.S_IFMT {
	case unix.S_IFREG:
		return 0
	case unix.S_IFDIR:
		return os.ModeDir
	case unix.S_IFLNK:
		return os.ModeSymlink
	case unix.S_IFIFO:
		return os.ModeNamedPipe
	case unix.S_IFSOCK:
		return os.ModeSocket
	case unix.S_IFCHR:
		return os.ModeDevice | os.ModeCharDevice
	case unix.S_IFBLK:
		return os.ModeDevice
	}
	return os.ModeIrregular
}
