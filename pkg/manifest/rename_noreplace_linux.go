package manifest

import "golang.org/x/sys/unix"

// renameatExcl is renameat2 with RENAME_NOREPLACE.
func renameatExcl(fromDir int, from string, toDir int, to string) error {
	return unix.Renameat2(fromDir, from, toDir, to, unix.RENAME_NOREPLACE)
}
