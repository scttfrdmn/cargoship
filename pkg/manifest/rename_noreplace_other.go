//go:build !linux && !darwin

package manifest

import "os"

// renameExclusive is errNoExclusiveRename: here renameNoReplace renames only
// when an Lstat finds nothing at newname (see renameNoReplace).
func renameExclusive(_ *os.Root, _, _ string) error {
	return errNoExclusiveRename
}
