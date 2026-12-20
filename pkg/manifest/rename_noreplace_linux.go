package manifest

import "golang.org/x/sys/unix"

// renameatExcl is renameat2 with RENAME_NOREPLACE, which a test makes
// answer as a kernel or filesystem without it does.
var renameatExcl = func(fromDir int, from string, toDir int, to string) error {
	return unix.Renameat2(fromDir, from, toDir, to, unix.RENAME_NOREPLACE)
}
