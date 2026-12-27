//go:build !windows

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// editorArgs is the program and the arguments that run editor, a command
// line from VISUAL or EDITOR that names no program as a whole, on path
// (#2892): the shell, as git runs an editor, which reads editor's words,
// quotes and all, and is given path as "$1", which it passes on as it is.
// editor is $0, which names the shell in its messages. The shell is given
// the PATH editorEnv makes, so it looks nothing up in the working directory.
func editorArgs(editor, path string) (string, []string) {
	return "/bin/sh", []string{"-c", editor + ` "$1"`, editor, path}
}

// editorEnv is the environment the editor runs in, and a note for stderr on
// it, or "" (#2892 review round 4): the run's, with PATH rebuilt from its
// absolute entries alone. A relative entry, ".", an empty one or any other,
// is dropped, and the note names it, so nothing the editor starts, the
// shell, env, nice, sudo or a script, can look a name up in the working
// directory, where anyone who can write to it could have put a program of
// that name. Go's exec refuses to run one found there (exec.ErrDot). With no
// absolute entry, an empty or unset PATH included, which the shell and
// execvp take as the working directory, the editor isn't run; shell says
// whether it runs through /bin/sh (editorArgs), for the error.
//
// Review rounds 1 to 3 refused the shell form while PATH had a relative entry,
// unless the command line named its program by path; but that program can
// look a name up in PATH itself, as /usr/bin/env vim does.
func editorEnv(editor string, shell bool) ([]string, string, error) {
	var kept, dropped []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		switch {
		case filepath.IsAbs(dir):
			kept = append(kept, dir)
		case !slices.Contains(dropped, dir):
			dropped = append(dropped, dir)
		}
	}
	if len(kept) == 0 {
		return nil, "", noAbsolutePATH(editor, shell, dropped)
	}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "PATH=") })
	env = append(env, "PATH="+strings.Join(kept, string(filepath.ListSeparator)))
	if len(dropped) == 0 {
		return env, "", nil
	}
	return env, fmt.Sprintf("the editor runs with PATH's relative entries %s dropped, so that nothing it starts "+
		"runs a program from the current directory", quotedList(dropped)), nil
}

// noAbsolutePATH is why editor isn't run with a PATH of no absolute entry,
// whose relative entries are dropped (editorEnv).
func noAbsolutePATH(editor string, shell bool, dropped []string) error {
	what := "PATH is empty or unset, so the shell would look in the current directory and could run a program from it"
	if len(dropped) > 0 {
		what = fmt.Sprintf("PATH has only the relative entries %s, so it could run a program from the current "+
			"directory", quotedList(dropped))
	}
	if shell {
		return fmt.Errorf("%q runs through /bin/sh, which looks up its command in each PATH entry, and %s; set PATH "+
			"to absolute directories", editor, what)
	}
	return fmt.Errorf("%q would run with no absolute PATH entry to look up the programs it starts, and %s; set "+
		"PATH to absolute directories", editor, what)
}
