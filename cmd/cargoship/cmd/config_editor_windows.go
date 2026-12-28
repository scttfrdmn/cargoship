//go:build windows

package cmd

import (
	"os"
	"os/exec"

	"golang.org/x/sys/windows"
)

// editorArgs is the program and the arguments that run editor, a command
// line from VISUAL or EDITOR that names no program as a whole, on path
// (#2892). Windows has no shell that reads git's form, so editor is split
// into words as Windows splits a command line ("C:\Program Files\Microsoft
// VS Code\bin\code.cmd" --wait), and path is passed after them, as one
// argument. One that can't be split is run as one program's name, as before.
// exec.Command looks the program up itself, and refuses one found only in
// the working directory (exec.ErrDot), so there is no shell to check for.
func editorArgs(editor, path string) (string, []string) {
	words, err := windows.DecomposeCommandLine(editor)
	if err != nil || len(words) == 0 {
		return editor, []string{path}
	}
	return words[0], append(words[1:], path)
}

// editorEnv is the environment the editor runs in, the PATH it is looked up
// in, and a note on that PATH: on Windows the run's own, its PATH, and none
// (#2892 review rounds 4 and 7). Windows looks a program up in the working
// directory before PATH whatever PATH holds, and exec.Command refuses one
// found there (exec.ErrDot), so a PATH without its relative entries would
// keep nothing from it.
func editorEnv() ([]string, string, string) { return nil, os.Getenv("PATH"), "" }

// editorLookPath is the program to run for editor, a command line that may
// name one as a whole: on Windows editor itself, once exec.LookPath finds it,
// as exec.Command looks it up again (#2892 review round 7).
func editorLookPath(editor, _ string) (string, error) {
	if _, err := exec.LookPath(editor); err != nil {
		return "", err
	}
	return editor, nil
}
