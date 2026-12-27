//go:build windows

package cmd

import "golang.org/x/sys/windows"

// editorArgs is the program and the arguments that run editor, a command
// line from VISUAL or EDITOR that names no program as a whole, on path
// (#2892). Windows has no shell that reads git's form, so editor is split
// into words as Windows splits a command line ("C:\Program Files\Microsoft
// VS Code\bin\code.cmd" --wait), and path is passed after them, as one
// argument. One that can't be split is run as one program's name, as before.
// exec.Command looks the program up itself, and refuses one found only in
// the working directory (exec.ErrDot), so there is no shell to check for.
func editorArgs(editor, path string) (string, []string, error) {
	words, err := windows.DecomposeCommandLine(editor)
	if err != nil || len(words) == 0 {
		return editor, []string{path}, nil
	}
	return words[0], append(words[1:], path), nil
}
