//go:build !windows

package cmd

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// shellMeta are the characters that make git run an editor's command line
// through the shell (prepare_shell_cmd, in run-command.c): with none, the
// value names a program, which runs as it is; with any, /bin/sh runs it.
const shellMeta = "|&;<>()$`\\\"' \t\n*?[#~=%"

// shellExpand are shellMeta's characters but the blanks: those the shell
// reads as more than a break between words.
const shellExpand = "|&;<>()$`\\\"'\n*?[#~=%"

// editorShellForm says whether editor, a command line from VISUAL or EDITOR
// found as no program as a whole, runs in the shell form (editorArgs): when
// it holds any of shellMeta, as git runs one (#2892 review round 9). One
// with none names a program, and one not found isn't run.
func editorShellForm(editor string) bool { return strings.ContainsAny(editor, shellMeta) }

// editorWholeProgram says whether editor may run as the program its whole
// value names, when one is found by that name: when it is an absolute path,
// or its only shell syntax is blanks, as v0.55.0 ran an unquoted path with a
// space in it (/Applications/Sublime Text.app/Contents/SharedSupport/bin/subl).
// #2892 review round 9: any other with shell syntax (~/bin/vim,
// $HOME/bin/vim) is run through the shell, which expands it, as git runs it.
// It was looked up as it is, a path relative to the working directory, so it
// was refused, or a file of that name under a directory named ~ or $HOME
// there was run. An absolute path is looked up nowhere but where it says.
func editorWholeProgram(editor string) bool {
	return filepath.IsAbs(editor) || !strings.ContainsAny(editor, shellExpand)
}

// editorArgs is the program and the arguments that run editor, a command
// line from VISUAL or EDITOR in the shell form (editorShellForm), on path
// (#2892): the shell, as git runs an editor, which reads editor's words,
// quotes and all, and is given path as "$1", which it passes on as it is.
// editor is $0, which names the shell in its messages. The shell is given
// the PATH editorEnv makes, so it looks nothing up in the working directory.
func editorArgs(editor, path string) (string, []string) {
	return "/bin/sh", []string{"-c", editor + ` "$1"`, editor, path}
}

// defaultEditorPATH is the PATH the editor is looked up in and runs with
// when the run's has no absolute entry (#2892 review round 7).
const defaultEditorPATH = "/usr/bin:/bin"

// editorEnv is the environment the editor runs in, the PATH it is looked up
// in (editorLookPath) and runs with, and a note for stderr on that PATH, or
// "" (#2892 review rounds 4 and 7). It is the run's environment, with PATH
// rebuilt from its absolute entries alone, in order, or defaultEditorPATH if
// it has none, as when it is empty, unset or all relative. A relative entry,
// ".", an empty one or any other, is dropped, so nothing the editor starts,
// the shell, env, nice, sudo or a script, can look a name up in the working
// directory through PATH, where anyone who can write to it could have put a
// program of that name. How an empty or unset PATH is searched varies by
// libc and shell, so the editor is given defaultEditorPATH explicitly. The
// note names the entries dropped and the PATH used.
//
// Review rounds 1 to 3 refused the shell form while PATH had a relative entry,
// unless the command line named its program by path, but that program can
// look a name up in PATH itself, as /usr/bin/env vim does; round 4 refused
// a PATH with no absolute entry, though an editor named by its full path
// looks nothing up.
func editorEnv() (env []string, path, note string) {
	raw, set := os.LookupEnv("PATH")
	var kept, dropped []string
	for _, dir := range filepath.SplitList(raw) {
		switch {
		case filepath.IsAbs(dir):
			kept = append(kept, dir)
		case !slices.Contains(dropped, dir):
			dropped = append(dropped, dir)
		}
	}
	path = strings.Join(kept, string(filepath.ListSeparator))
	switch {
	case len(kept) == 0 && len(dropped) == 0:
		path = defaultEditorPATH
		state := "unset"
		if set {
			state = "empty"
		}
		note = fmt.Sprintf("PATH is %s, so the editor runs with PATH %s", state, path)
	case len(kept) == 0:
		path = defaultEditorPATH
		note = fmt.Sprintf("the editor runs with PATH's relative entries %s dropped, so that nothing it starts runs "+
			"a program from the current directory, and with PATH %s, as no entry is left", quotedList(dropped), path)
	case len(dropped) > 0:
		note = fmt.Sprintf("the editor runs with PATH's relative entries %s dropped, so that nothing it starts runs "+
			"a program from the current directory: PATH %s", quotedList(dropped), path)
	}
	env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "PATH=") })
	return append(env, "PATH="+path), path, note
}

// editorLookPath is the program to run for editor, a command line that may
// name one as a whole, looked up as it is to run (#2892 review round 7): a
// name with a "/" in it as it is, any other in each directory of path, the
// PATH editorEnv gives the editor, so the lookup and the run agree, and
// neither looks in the working directory. exec.LookPath looked in the run's
// PATH, so with PATH=.:/usr/bin and a stray ./vim, EDITOR=vim was refused
// (exec.ErrDot) while EDITOR='vim -f' ran /usr/bin/vim.
func editorLookPath(editor, path string) (string, error) {
	if strings.Contains(editor, "/") {
		return exec.LookPath(editor)
	}
	for _, dir := range filepath.SplitList(path) {
		if p, err := exec.LookPath(filepath.Join(dir, editor)); err == nil {
			return p, nil
		}
	}
	return "", &exec.Error{Name: editor, Err: exec.ErrNotFound}
}
