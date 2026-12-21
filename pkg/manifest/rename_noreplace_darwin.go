package manifest

import "golang.org/x/sys/unix"

// renameatExcl is renameatx_np with RENAME_EXCL.
func renameatExcl(fromDir int, from string, toDir int, to string) error {
	return unix.RenameatxNp(fromDir, from, toDir, to, unix.RENAME_EXCL)
}
