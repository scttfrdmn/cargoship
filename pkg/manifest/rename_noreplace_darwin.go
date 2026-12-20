package manifest

import "golang.org/x/sys/unix"

// renameatExcl is renameatx_np with RENAME_EXCL, which a test makes answer
// as a filesystem without it does.
var renameatExcl = func(fromDir int, from string, toDir int, to string) error {
	return unix.RenameatxNp(fromDir, from, toDir, to, unix.RENAME_EXCL)
}
