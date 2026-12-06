//go:build unix

package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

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
// refuses it. A file another process holds a lease on is waited for, under
// ctx, when wait is set (openLeasedRetry).
func openBelowRoot(ctx context.Context, sourceDir, rel, fullPath string, wait bool) (*os.File, error) {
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
		fd, err := openLeasedRetry(ctx, dir, leaf, fullPath, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC|flag, wait)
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
		fd, err := openat(dir, name, flags, 0)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

// openat is unix.Openat; tests replace it.
var openat = unix.Openat

// leaseBreakWait bounds how long openLeasedRetry waits for a lease to be
// broken: Linux's default /proc/sys/fs/lease-break-time, 45 s, after which the
// kernel breaks the lease itself.
var leaseBreakWait = 45 * time.Second

// openLeasedRetry is openatRetry for the file, opened O_NONBLOCK (#1711
// review). On Linux an O_NONBLOCK open of a file another process holds a
// conflicting lease on (an SMB or NFS server, for a client's cached copy)
// fails with EWOULDBLOCK at once, rather than blocking while the lease is
// broken; the break still starts. It is retried, with a backoff, until the
// holder has let go or leaseBreakWait has passed, and then the error names the
// lease.
//
// #1732 review round 3: the wait ends when ctx does, with ctx's error, so an
// interrupt isn't held up by leased files. Without wait (the compression
// probe) a leased file is refused at once.
func openLeasedRetry(ctx context.Context, dir int, name, fullPath string, flags int, wait bool) (int, error) {
	deadline := time.Now().Add(leaseBreakWait)
	backoff := 10 * time.Millisecond
	for {
		fd, err := openatRetry(dir, name, flags)
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return fd, err
		}
		if !wait {
			return -1, fmt.Errorf("another process holds a lease on %s (as an SMB or NFS server does for a "+
				"client's cached copy): %w", filepath.Base(fullPath), err)
		}
		if time.Now().Add(backoff).After(deadline) {
			return -1, fmt.Errorf("another process holds a lease on %s (as an SMB or NFS server does for a "+
				"client's cached copy), and it wasn't given up within %s: %w", filepath.Base(fullPath), leaseBreakWait, err)
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return -1, fmt.Errorf("waiting for another process to give up its lease on %s: %w",
				filepath.Base(fullPath), ctx.Err())
		case <-t.C:
		}
		if backoff *= 2; backoff > time.Second {
			backoff = time.Second
		}
	}
}

// openedIdentity is the identity of the file f is open on, as
// scanTrail.identity gives the scan's (statIdentity).
func openedIdentity(f *os.File) (string, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return "", err
	}
	var id string
	var statErr error
	if err := rc.Control(func(fd uintptr) {
		id, _, statErr = statIdentity(int(fd), "") //nolint:gosec // G115: a descriptor fits an int
	}); err != nil {
		return "", err
	}
	return id, statErr
}

// scanDir is a directory the scan holds open: a descriptor.
type scanDir = int

// openScanRoot opens the scan's root directory, by its path: a link there is
// followed, as openBelowRoot follows one (it is the source the user named).
func openScanRoot(path string) (scanDir, error) {
	fd, err := openatRetry(unix.AT_FDCWD, path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC)
	if err != nil {
		return -1, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return fd, nil
}

// openScanDir opens directory name in parent, relative to parent and without
// following a link, as openBelowRoot opens each directory on a path. It is
// errNowLink when name is now a link, and errNoLongerDir when it is now
// something else.
func openScanDir(parent scanDir, name string) (scanDir, error) {
	fd, err := openatRetry(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC)
	if err == nil {
		return fd, nil
	}
	if _, mode, serr := statIdentity(parent, name); serr == nil {
		switch {
		case mode&os.ModeSymlink != 0:
			return -1, errNowLink
		case !mode.IsDir():
			return -1, errNoLongerDir
		}
	}
	return -1, &os.PathError{Op: "openat", Path: name, Err: err}
}

// entryIdentity is the identity of name in parent, not following a link, and
// its type.
func entryIdentity(parent scanDir, name string) (string, os.FileMode, error) {
	id, mode, err := statIdentity(parent, name)
	if err != nil {
		return "", 0, &os.PathError{Op: "fstatat", Path: name, Err: err}
	}
	return id, mode, nil
}

// closeScanDir closes a directory openScanRoot or openScanDir opened.
func closeScanDir(d scanDir) { _ = unix.Close(d) }

// fstatIdentity is statIdentity with fstatat (fstat when name is ""), and
// birth is the birth time stat gives, "" if none.
func fstatIdentity(dir int, name string, birth func(*unix.Stat_t) string) (string, os.FileMode, error) {
	var st unix.Stat_t
	err := ignoringEINTR(func() error {
		if name == "" {
			return unix.Fstat(dir, &st)
		}
		return unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	})
	if err != nil {
		return "", 0, err
	}
	//nolint:gosec // G115: a mode is 16 or 32 bits
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino) + birth(&st), modeType(uint32(st.Mode)), nil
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
