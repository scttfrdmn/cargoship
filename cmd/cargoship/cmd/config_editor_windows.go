//go:build windows

package cmd

import "golang.org/x/sys/windows"

// editorArgs is the program and the arguments that run editor, a command
// line from VISUAL or EDITOR that names no program as a whole, on path
// (#2892). Windows has no shell that reads git's form, so editor is split
// into words as Windows splits a command line ("C:\Program Files\Microsoft
// VS Code\bin\code.cmd" --wait), and path is passed after them, as one
// argument. One that can't be split is run as one program's name, as before.
func editorArgs(editor, path string) (string, []string) {
	words, err := windows.DecomposeCommandLine(editor)
	if err != nil || len(words) == 0 {
		return editor, []string{path}
	}
	return words[0], append(words[1:], path)
}
