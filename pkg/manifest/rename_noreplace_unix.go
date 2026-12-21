//go:build linux || darwin

package manifest

import (
	"errors"
	"os"
	"path"

	"golang.org/x/sys/unix"
)

// renameExclusive renames oldname to newname, both inside root, by the
// kernel's rename that refuses to replace (renameatExcl), relative to their
// directories as root opens them, so the rename stays inside root as
// root.Rename's does. Something at newname, or at a name its directory takes
// as the same one, fails it with EEXIST, which wraps fs.ErrExist. A kernel
// or filesystem without that rename fails it with errNoExclusiveRename. A
// file and its temporary file share a directory, which is opened once (the
// #2640 review).
func renameExclusive(root *os.Root, oldname, newname string) error {
	fromDir, toDir := path.Dir(oldname), path.Dir(newname)
	from, err := root.Open(fromDir)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: err}
	}
	defer func() { _ = from.Close() }()
	to := from
	if toDir != fromDir {
		if to, err = root.Open(toDir); err != nil {
			return &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: err}
		}
		defer func() { _ = to.Close() }()
	}
	err = renameatExcl(int(from.Fd()), path.Base(oldname), int(to.Fd()), path.Base(newname))
	switch {
	case err == nil:
		return nil
	case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.ENOTSUP),
		errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.EPERM):
		// Linux: a filesystem whose rename takes no flags (NFS, a FUSE
		// daemon without rename2), a kernel before 3.15, or a seccomp
		// filter: Docker's default profile, and older ones, answer a
		// syscall they don't know with EPERM (the #2640 review). macOS: a
		// filesystem without RENAME_EXCL. A real permission problem is
		// found again by the rename after the Lstat (renameNoReplace).
		return errNoExclusiveRename
	}
	return &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: err}
}
