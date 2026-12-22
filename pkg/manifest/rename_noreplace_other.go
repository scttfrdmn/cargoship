//go:build !linux && !darwin

package manifest

import "os"

// renameExclusive is errNoExclusiveRename: here renameNoReplace renames only
// when an Lstat finds nothing at newname (see renameNoReplace).
func renameExclusive(_ *os.Root, _ func(int, string, int, string) error, _, _ string) error {
	return errNoExclusiveRename
}

// deviceOf is unknown here, where renameNoReplace never asks for a rename
// that refuses to replace.
func deviceOf(*os.File) device { return device{} }
