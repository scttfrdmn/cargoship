//go:build unix

package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfigEdit_RunsNoEditorFoundInTheWorkingDirectory pins #2892 review
// round 1: Go's exec refuses a program found through a "." or empty PATH
// entry (exec.ErrDot), as v0.55.0's config --edit did ("cannot run
// executable found relative to current directory"). editorCommand took that
// for a name it couldn't find and ran the value through /bin/sh, which ran
// ./vim from the working directory, where anyone who can write to it could
// have put one. Neither form runs it now: a name found only there is
// refused, and the shell is given PATH without its relative entries, with a
// note that says so (review round 4), so it looks nowhere else.
//
// #2892 review round 2: and with PATH empty or unset, it isn't run. That
// PATH has no entries (filepath.SplitList), and exec.LookPath found nothing,
// which isn't ErrDot, but /bin/sh, given no PATH, looks in the working
// directory.
func TestConfigEdit_RunsNoEditorFoundInTheWorkingDirectory(t *testing.T) {
	isolatedHome(t)
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	require.NoError(t, os.WriteFile(path, []byte("aws:\n  region: eu-west-1\n"), 0o600))
	marker := filepath.Join(t.TempDir(), "ran")
	cwd := t.TempDir()
	t.Chdir(cwd)
	require.NoError(t, os.WriteFile(filepath.Join(cwd, "planted-editor"),
		[]byte("#!/bin/sh\necho ran > "+shellQuote(marker)+"\n"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(cwd, "sub"), 0o755))
	clean := os.Getenv("PATH")

	for _, tc := range []struct {
		name, path, editor string
		unset              bool // PATH unset, not tc.path
	}{
		{name: "a . entry", path: ".:" + clean, editor: "planted-editor"},
		{name: "an empty entry", path: clean + ":", editor: "planted-editor"},
		{name: "a relative entry", path: "sub/..:" + clean, editor: "planted-editor"},
		{name: "a relative entry, with arguments", path: "sub/..:" + clean, editor: "planted-editor -w"},
		{name: "a . entry, with arguments", path: ".:" + clean, editor: "planted-editor -w"},
		{name: "an empty entry, with arguments", path: clean + ":", editor: "planted-editor -w"},
		{name: "an empty PATH", path: "", editor: "planted-editor"},
		{name: "an empty PATH, with arguments", path: "", editor: "planted-editor -w"},
		{name: "PATH unset", unset: true, editor: "planted-editor"},
		{name: "PATH unset, with arguments", unset: true, editor: "planted-editor -w"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.RemoveAll(marker))
			t.Setenv("PATH", tc.path) // and restored after the test, unset or not
			if tc.unset {
				require.NoError(t, os.Unsetenv("PATH"))
			}
			t.Setenv("VISUAL", "")
			t.Setenv("EDITOR", tc.editor)
			out, err := runRootAll(t, "config", "--edit", "--file", path)
			assert.NoFileExists(t, marker, "the editor in the working directory ran:\n%s", out)
			require.Error(t, err, out)
			// The refusal, or the note on the PATH the shell is given.
			assert.Contains(t, err.Error()+"\n"+out, "current directory")
		})
	}
}

// TestConfigEdit_RunsAnEditorNamedByItsPath pins #2892 review round 3: the
// shell form was refused while PATH had a relative entry, even when the shell
// looks nothing up in PATH: a command line whose first word is a program's
// path, such as /usr/local/bin/code --wait. A full path alone, the way round
// the refusal, can't pass --wait. Such a command line runs now, given PATH
// without its relative entries (review round 4). Nothing else on the line
// runs a program from the working directory: a later command (; vim), a
// substitution, an assignment, a quote. With no absolute PATH entry, an
// empty or unset PATH included, nothing runs.
func TestConfigEdit_RunsAnEditorNamedByItsPath(t *testing.T) {
	isolatedHome(t)
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	require.NoError(t, os.WriteFile(path, []byte("aws:\n  region: eu-west-1\n"), 0o600))
	planted, good := filepath.Join(t.TempDir(), "planted-ran"), filepath.Join(t.TempDir(), "good-ran")
	cwd := t.TempDir()
	t.Chdir(cwd)
	require.NoError(t, os.WriteFile(filepath.Join(cwd, "planted-editor"),
		[]byte("#!/bin/sh\necho ran > "+shellQuote(planted)+"\n"), 0o755))
	goodScript := []byte("#!/bin/sh\necho ran > " + shellQuote(good) + "\n")
	require.NoError(t, os.Mkdir(filepath.Join(cwd, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cwd, "sub", "good-editor"), goodScript, 0o755))
	abs := filepath.Join(wordSafeDir(t), "good-editor")
	require.NoError(t, os.WriteFile(abs, goodScript, 0o755))
	clean := os.Getenv("PATH")

	paths := []struct {
		name, path string
		unset      bool
		none       bool // no absolute entry, so nothing runs
	}{
		{name: "a . entry", path: ".:" + clean},
		{name: "an empty entry", path: clean + ":"},
		{name: "an empty PATH", path: "", none: true},
		{name: "PATH unset", unset: true, none: true},
		{name: "only relative entries", path: ".::sub", none: true},
	}
	for _, p := range paths {
		for _, tc := range []struct {
			editor string
			runs   bool
		}{
			{editor: abs, runs: true}, // run as a program, not by the shell
			{editor: abs + " --wait", runs: true},
			{editor: " " + abs + "\t--wait  -n", runs: true},
			{editor: abs + " --user-data-dir=/x --wait", runs: true},
			{editor: "sub/good-editor -w", runs: true},
			{editor: "./sub/good-editor -w", runs: true},
			// What the shell could read as more than one command, or whose
			// first word it could read as other than a program's path. It
			// runs what it runs, but finds no planted-editor.
			{editor: abs + " -w; planted-editor"},
			{editor: abs + " -w && planted-editor"},
			{editor: abs + " -w | planted-editor"},
			{editor: abs + " -w\nplanted-editor"},
			{editor: abs + " $(planted-editor)"},
			{editor: abs + " `planted-editor`"},
			{editor: abs + " -w > x & planted-editor"},
			{editor: "X=" + abs + " planted-editor -w"},
			{editor: "planted-editor -w " + abs},
			{editor: `"` + abs + `" -w`},
			{editor: `\` + abs + " -w"},
			{editor: "$HOME/../" + abs + " -w"},
			{editor: "~/" + abs + " -w"},
			{editor: abs + "* -w"},
		} {
			t.Run(p.name+", "+tc.editor, func(t *testing.T) {
				require.NoError(t, os.RemoveAll(planted))
				require.NoError(t, os.RemoveAll(good))
				t.Setenv("PATH", p.path)
				if p.unset {
					require.NoError(t, os.Unsetenv("PATH"))
				}
				t.Setenv("VISUAL", "")
				t.Setenv("EDITOR", tc.editor)
				out, err := runRootAll(t, "config", "--edit", "--file", path)
				assert.NoFileExists(t, planted, "the editor in the working directory ran:\n%s", out)
				switch {
				case p.none:
					require.Error(t, err, out)
					assert.Contains(t, err.Error(), "current directory")
					assert.NoFileExists(t, good, "an editor ran with no absolute PATH entry:\n%s", out)
				case tc.runs:
					require.NoError(t, err, out)
					assert.FileExists(t, good, "the editor named by its path didn't run:\n%s", out)
				}
			})
		}
	}
}

// wordSafeDir is a new directory whose path the shell reads as one plain
// word: t.TempDir(), unless TMPDIR's path has a space in it or another
// character the shell reads, as it can on macOS, and then one under /tmp.
func wordSafeDir(t *testing.T) string {
	t.Helper()
	if dir := t.TempDir(); !strings.ContainsAny(dir, " \t\n$`;|&<>()\\'\"=*?[~{#") {
		return dir
	}
	dir, err := os.MkdirTemp("/tmp", "cargoship-2892-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// TestConfigEdit_NothingTheEditorStartsReachesTheWorkingDirectory pins #2892
// review round 4: a command line that named its program by path skipped the
// PATH check, but the program can look a name up in PATH itself, so with a
// "." entry /usr/bin/env planted-editor ran ./planted-editor, as nice, sh -c,
// xargs and sudo -e can. The editor now runs with PATH rebuilt from its
// absolute entries alone, in either form, and a note names those dropped, so
// nothing the editor starts can reach the working directory through PATH.
func TestConfigEdit_NothingTheEditorStartsReachesTheWorkingDirectory(t *testing.T) {
	isolatedHome(t)
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	require.NoError(t, os.WriteFile(path, []byte("aws:\n  region: eu-west-1\n"), 0o600))
	planted := filepath.Join(t.TempDir(), "planted-ran")
	cwd := t.TempDir()
	t.Chdir(cwd)
	require.NoError(t, os.WriteFile(filepath.Join(cwd, "planted-editor"),
		[]byte("#!/bin/sh\necho ran > "+shellQuote(planted)+"\n"), 0o755))
	clean := os.Getenv("PATH")
	dirs := filepath.SplitList(clean)
	require.NotEmpty(t, dirs)

	var editors []string
	if _, err := os.Stat("/usr/bin/env"); err == nil {
		editors = append(editors, "/usr/bin/env planted-editor", "/usr/bin/env planted-editor -w")
	}
	if nice, err := exec.LookPath("nice"); err == nil && filepath.IsAbs(nice) && !strings.ContainsAny(nice, " \t") {
		editors = append(editors, "nice planted-editor", nice+" planted-editor")
	}
	editors = append(editors, "sh -c planted-editor", "/bin/sh -c planted-editor")

	for _, p := range []struct{ name, path, dropped string }{
		{"a . entry", ".:" + clean, `"."`},
		{"an empty entry", dirs[0] + "::" + strings.Join(dirs[1:], ":"), `""`},
		{"a trailing ':'", clean + ":", `""`},
	} {
		for _, editor := range editors {
			t.Run(p.name+", "+editor, func(t *testing.T) {
				require.NoError(t, os.RemoveAll(planted))
				t.Setenv("PATH", p.path)
				t.Setenv("VISUAL", "")
				t.Setenv("EDITOR", editor)
				out, err := runRootAll(t, "config", "--edit", "--file", path)
				assert.NoFileExists(t, planted, "the editor in the working directory ran:\n%s", out)
				assert.Error(t, err, "planted-editor is found nowhere else:\n%s", out)
			})
		}
	}

	// The editor itself is given that PATH, in either form, with a note.
	log := filepath.Join(t.TempDir(), "path.log")
	recorder := filepath.Join(wordSafeDir(t), "path-editor")
	require.NoError(t, os.WriteFile(recorder, []byte("#!/bin/sh\nprintf '%s' \"$PATH\" > "+shellQuote(log)+"\n"), 0o755))
	for _, editor := range []string{recorder, recorder + " --wait"} {
		for _, p := range []struct{ name, path, want, dropped string }{
			{"a . entry", ".:" + clean, clean, `"."`},
			{"a trailing ':'", clean + ":", clean, `""`},
			{"relative entries among them", "sub:" + clean + ":.:" + dirs[0] + "::", clean + ":" + dirs[0], `"sub", "." and ""`},
		} {
			t.Run("the PATH the editor is given, "+p.name+", "+editor, func(t *testing.T) {
				require.NoError(t, os.RemoveAll(log))
				t.Setenv("PATH", p.path)
				t.Setenv("VISUAL", "")
				t.Setenv("EDITOR", editor)
				out, err := runRootAll(t, "config", "--edit", "--file", path)
				require.NoError(t, err, out)
				got, err := os.ReadFile(log)
				require.NoError(t, err, "the editor didn't run:\n%s", out)
				assert.Equal(t, p.want, string(got), "the editor's PATH")
				assert.Contains(t, out, "PATH's relative entries "+p.dropped, "a note names the entries dropped:\n%s", out)
			})
		}
	}
}
