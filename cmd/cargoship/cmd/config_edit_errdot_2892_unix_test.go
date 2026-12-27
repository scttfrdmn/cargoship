//go:build unix

package cmd

import (
	"os"
	"path/filepath"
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
