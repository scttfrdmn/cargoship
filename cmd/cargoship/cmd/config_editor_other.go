//go:build !windows

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
)

// editorArgs is the program and the arguments that run editor, a command
// line from VISUAL or EDITOR that names no program as a whole, on path
// (#2892): the shell, as git runs an editor, which reads editor's words,
// quotes and all, and is given path as "$1", which it passes on as it is.
// editor is $0, which names the shell in its messages.
//
// #2892 review round 1: it is refused while PATH has a relative entry, ".",
// an empty one or any other that isn't absolute. The shell looks up the
// command's name in each, so it would run a program of that name from the
// working directory, which Go's exec refuses to (exec.ErrDot).
//
// #2892 review round 2: so is it while PATH is empty or unset, which has no
// entries to refuse: the shell, given no PATH, looks in the working
// directory.
func editorArgs(editor, path string) (string, []string, error) {
	dirs := filepath.SplitList(os.Getenv("PATH"))
	if len(dirs) == 0 {
		return "", nil, fmt.Errorf("%q runs through /bin/sh, which looks up its command in each PATH entry, and "+
			"PATH is empty or unset, so the shell would look in the current directory and could run a program "+
			"from it; set PATH to absolute directories", editor)
	}
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) {
			return "", nil, fmt.Errorf("%q runs through /bin/sh, which looks up its command in each PATH entry, and "+
				"PATH has the relative entry %q, so it could run a program from the current directory; remove the "+
				"relative entry from PATH", editor, dir)
		}
	}
	return "/bin/sh", []string{"-c", editor + ` "$1"`, editor, path}, nil
}
