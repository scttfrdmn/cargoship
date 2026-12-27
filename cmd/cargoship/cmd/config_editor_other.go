//go:build !windows

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
//
// #2892 review round 3: but not when the shell looks nothing up in PATH, a
// command line that is one command naming its program by path
// (namesItsProgram), such as /usr/local/bin/code --wait.
func editorArgs(editor, path string) (string, []string, error) {
	if err := shellLookupSafe(editor); err != nil {
		return "", nil, err
	}
	return "/bin/sh", []string{"-c", editor + ` "$1"`, editor, path}, nil
}

// shellLookupSafe reports why the shell, running editor, could run a program
// from the working directory, or nil if it can't: editor names its program
// by path, or each PATH entry is absolute.
func shellLookupSafe(editor string) error {
	if namesItsProgram(editor) {
		return nil
	}
	dirs := filepath.SplitList(os.Getenv("PATH"))
	if len(dirs) == 0 {
		return fmt.Errorf("%q runs through /bin/sh, which looks up its command in each PATH entry, and "+
			"PATH is empty or unset, so the shell would look in the current directory and could run a program "+
			"from it; set PATH to absolute directories", editor)
	}
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) {
			return fmt.Errorf("%q runs through /bin/sh, which looks up its command in each PATH entry, and "+
				"PATH has the relative entry %q, so it could run a program from the current directory; remove the "+
				"relative entry from PATH", editor, dir)
		}
	}
	return nil
}

// shellLineMeta are the characters with which the shell could read a command
// line as more than one command, or run one to make a word: ; & | and a
// newline end a command, $ and ` substitute one, < > ( ) redirect or group,
// and \ ' " quote, which hides the others from a check of the characters.
const shellLineMeta = "\n;&|$`<>()\\'\""

// shellWordMeta are the characters with which the shell could read a command's
// first word as other than the path it spells: an assignment (=), a pattern
// (* ? [), a home directory (~), a brace (as bash does) or a comment (#).
const shellWordMeta = "=*?[~{#"

// namesItsProgram reports whether the shell, running editor, runs one command
// whose program it is given by path, which it runs without a PATH lookup:
// editor holds none of shellLineMeta, and its first word, as the shell
// splits words, at spaces and tabs, holds a "/" and none of shellWordMeta
// (#2892 review round 3). Anything else is taken to look a name up in PATH.
func namesItsProgram(editor string) bool {
	if strings.ContainsAny(editor, shellLineMeta) {
		return false
	}
	first := strings.TrimLeft(editor, " \t")
	if i := strings.IndexAny(first, " \t"); i >= 0 {
		first = first[:i]
	}
	return strings.Contains(first, "/") && !strings.ContainsAny(first, shellWordMeta)
}
