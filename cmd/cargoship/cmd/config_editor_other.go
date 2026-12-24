//go:build !windows

package cmd

// editorArgs is the program and the arguments that run editor, a command
// line from VISUAL or EDITOR that names no program as a whole, on path
// (#2892): the shell, as git runs an editor, which reads editor's words,
// quotes and all, and is given path as "$1", which it passes on as it is.
// editor is $0, which names the shell in its messages.
func editorArgs(editor, path string) (string, []string) {
	return "/bin/sh", []string{"-c", editor + ` "$1"`, editor, path}
}
