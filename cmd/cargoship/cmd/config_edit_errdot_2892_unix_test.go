//go:build unix

package cmd

import (
	"os"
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
// refused, and the shell form is refused while PATH has a relative entry,
// since the shell would look there too.
//
// #2892 review round 2: so is it while PATH is empty or unset. That PATH has
// no entries (filepath.SplitList), so none was refused, and exec.LookPath
// found nothing, which isn't ErrDot, but /bin/sh, given no PATH, looks in the
// working directory.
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
			assert.Contains(t, err.Error(), "current directory")
		})
	}
}

// TestConfigEdit_RunsAnEditorNamedByItsPathWhatever_PATH_Holds pins #2892
// review round 3: the shell form was refused while PATH had a relative entry,
// or none, even when the shell looks nothing up in PATH: a command line whose
// first word is a program's path, such as /usr/local/bin/code --wait. A full
// path alone, the way round the refusal, can't pass --wait. Such a command
// line runs now, whatever PATH holds. One the shell could read as more than
// that one command, or whose first word it could read as other than a path,
// is refused as before: a later command (; vim), a substitution, an
// assignment, a quote.
func TestConfigEdit_RunsAnEditorNamedByItsPathWhatever_PATH_Holds(t *testing.T) {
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
	}{
		{name: "a . entry", path: ".:" + clean},
		{name: "an empty entry", path: clean + ":"},
		{name: "an empty PATH", path: ""},
		{name: "PATH unset", unset: true},
	}
	for _, p := range paths {
		for _, tc := range []struct {
			editor string
			runs   bool
		}{
			{editor: abs + " --wait", runs: true},
			{editor: " " + abs + "\t--wait  -n", runs: true},
			{editor: abs + " --user-data-dir=/x --wait", runs: true},
			{editor: "sub/good-editor -w", runs: true},
			{editor: "./sub/good-editor -w", runs: true},
			// What the shell could read as more than one command, or whose
			// first word it could read as other than a program's path.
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
				if tc.runs {
					require.NoError(t, err, out)
					assert.FileExists(t, good, "the editor named by its path didn't run:\n%s", out)
					return
				}
				require.Error(t, err, out)
				assert.Contains(t, err.Error(), "current directory")
				assert.NoFileExists(t, good, "a refused command line ran:\n%s", out)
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
