//go:build unix

package sourcefs

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Handle is a directory's descriptor.
type Handle = int

// invalidHandle is the Handle of no directory.
const invalidHandle Handle = -1

// errNameTooLong is a walk's error for a path PATH_MAX or longer (pathMax).
var errNameTooLong error = unix.ENAMETOOLONG

// pathLen is the length of path that pathMax bounds: its bytes, as the
// kernel counts them.
func pathLen(path string) int { return len(path) }

// openRoot opens the directory at path, following a link at path.
func openRoot(path string) (*os.File, error) {
	fd, err := openatRetry(unix.AT_FDCWD, path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

// reopen opens the directory dir is open on again, relative to dir: "." in
// it is the directory itself, whatever its path names now.
func reopen(dir *os.File) (Handle, error) {
	return withFd(dir, func(fd int) (int, error) {
		nfd, err := openatRetry(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC)
		if err != nil {
			return invalidHandle, &os.PathError{Op: "openat", Path: dir.Name(), Err: err}
		}
		return nfd, nil
	})
}

// reopenDir is reopen, as a file.
func reopenDir(dir *os.File) (*os.File, error) {
	fd, err := reopen(dir)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), dir.Name()), nil
}

// openDirAt opens directory name in the directory parent is open on,
// relative to it and without following a link, as path.
func openDirAt(parent *os.File, name, path string) (*os.File, error) {
	fd, err := withFd(parent, func(pfd int) (int, error) {
		return openatRetry(pfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC)
	})
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

// lstatAt is the lstat of name in the directory dir is open on, as path:
// fstatat, relative to dir, without following a link.
func lstatAt(dir *os.File, name, path string) (fs.FileInfo, error) {
	var st unix.Stat_t
	_, err := withFd(dir, func(fd int) (int, error) {
		for {
			err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
			if !errors.Is(err, unix.EINTR) {
				return 0, err
			}
		}
	})
	if err != nil {
		return nil, &os.PathError{Op: "lstat", Path: path, Err: err}
	}
	return &fileInfo{name: name, st: st}, nil
}

// withFd calls fn with dir's descriptor, which stays open while fn runs.
func withFd(dir *os.File, fn func(fd int) (int, error)) (int, error) {
	rc, err := dir.SyscallConn()
	if err != nil {
		return invalidHandle, err
	}
	var n int
	var fnErr error
	if err := rc.Control(func(fd uintptr) { n, fnErr = fn(int(fd)) }); err != nil { //nolint:gosec // G115: a descriptor fits an int
		return invalidHandle, err
	}
	return n, fnErr
}

// openatRetry is unix.Openat, retried on EINTR as package os retries its
// opens.
func openatRetry(dir int, name string, flags int) (int, error) {
	for {
		fd, err := unix.Openat(dir, name, flags, 0)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

// fileInfo is an fstatat's stat, as os.Lstat gives one. Sys is the
// *unix.Stat_t, not the *syscall.Stat_t os.Lstat gives (SameFile).
type fileInfo struct {
	name string
	st   unix.Stat_t
}

func (fi *fileInfo) Name() string       { return fi.name }
func (fi *fileInfo) Size() int64        { return fi.st.Size }
func (fi *fileInfo) Mode() fs.FileMode  { return fileMode(uint32(fi.st.Mode)) } //nolint:gosec // G115: a mode is 16 or 32 bits
func (fi *fileInfo) ModTime() time.Time { return time.Unix(fi.st.Mtim.Unix()) }
func (fi *fileInfo) IsDir() bool        { return fi.Mode().IsDir() }
func (fi *fileInfo) Sys() any           { return &fi.st }

// fileMode is the fs.FileMode of st_mode m, as package os gives it.
func fileMode(m uint32) fs.FileMode {
	mode := fs.FileMode(m & 0o777)
	switch m & unix.S_IFMT {
	case unix.S_IFBLK:
		mode |= fs.ModeDevice
	case unix.S_IFCHR:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	case unix.S_IFDIR:
		mode |= fs.ModeDir
	case unix.S_IFIFO:
		mode |= fs.ModeNamedPipe
	case unix.S_IFLNK:
		mode |= fs.ModeSymlink
	case unix.S_IFSOCK:
		mode |= fs.ModeSocket
	}
	if m&unix.S_ISGID != 0 {
		mode |= fs.ModeSetgid
	}
	if m&unix.S_ISUID != 0 {
		mode |= fs.ModeSetuid
	}
	if m&unix.S_ISVTX != 0 {
		mode |= fs.ModeSticky
	}
	return mode
}

// SameFile reports whether a and b, each an lstat of this package's (a
// walk's, Dir.Lstat) or of package os, are of one file: the same device and
// inode. os.SameFile takes only package os's.
func SameFile(a, b fs.FileInfo) bool {
	da, ia, ok := devIno(a)
	db, ib, ok2 := devIno(b)
	return ok && ok2 && da == db && ia == ib
}

// devIno is the device and inode fi's Sys gives, and whether it gives them.
func devIno(fi fs.FileInfo) (dev, ino uint64, ok bool) {
	if fi == nil {
		return 0, 0, false
	}
	switch st := fi.Sys().(type) {
	case *unix.Stat_t:
		return uint64(st.Dev), uint64(st.Ino), true //nolint:gosec,unconvert // G115: a device number, as stat gives it; its type is the OS's
	case *syscall.Stat_t:
		return uint64(st.Dev), uint64(st.Ino), true //nolint:gosec,unconvert // G115: as above
	}
	return 0, 0, false
}
