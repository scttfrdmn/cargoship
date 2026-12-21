//go:build linux || darwin

package manifest

import (
	"errors"
	"os"
	"path"
	"syscall"

	"golang.org/x/sys/unix"
)

// renameExclusive renames oldname to newname, both inside root, by the
// kernel's rename that refuses to replace (renameatExcl, or renameat when a
// test sets it), relative to their directories as root opens them, so the
// rename stays inside root as root.Rename's does. Something at newname, or
// at a name its directory takes as the same one, fails it with EEXIST, which
// wraps fs.ErrExist. A kernel or filesystem without that rename fails it
// with errNoExclusiveRename, and an EPERM with errExclusiveRenameRefused. A
// file and its temporary file share a directory, which is opened once (the
// #2640 review).
func renameExclusive(root *os.Root, renameat func(fromDir int, from string, toDir int, to string) error,
	oldname, newname string) error {
	if renameat == nil {
		renameat = renameatExcl
	}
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
	err = renameat(int(from.Fd()), path.Base(oldname), int(to.Fd()), path.Base(newname))
	switch {
	case err == nil:
		return nil
	case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.ENOTSUP),
		errors.Is(err, unix.EOPNOTSUPP):
		// Linux: a filesystem whose rename takes no flags (NFS, a FUSE
		// daemon without rename2), or a kernel before 3.15. macOS: a
		// filesystem without RENAME_EXCL.
		return errNoExclusiveRename
	case errors.Is(err, unix.EPERM):
		// A seccomp filter: Docker's default profile, and older ones,
		// answer a syscall they don't know with EPERM (the #2640 review).
		// Or a directory that refuses the rename, which the rename after
		// the Lstat finds again (renameNoReplace).
		return errExclusiveRenameRefused
	}
	return &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: err}
}

// deviceOf is the filesystem f is on: its st_dev (the #2640 review's second
// round, item 2). A restore takes it from the temporary file it has just
// made, in the directory renameExclusive renames it in, so it costs no
// lookup of the directory.
func deviceOf(f *os.File) device {
	fi, err := f.Stat()
	if err != nil {
		return device{}
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return device{}
	}
	return device{id: uint64(st.Dev), known: true}
}
