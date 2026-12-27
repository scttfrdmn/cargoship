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

	for _, tc := range []struct{ name, path, editor string }{
		{"a . entry", ".:" + clean, "planted-editor"},
		{"an empty entry", clean + ":", "planted-editor"},
		{"a relative entry", "sub/..:" + clean, "planted-editor"},
		{"a relative entry, with arguments", "sub/..:" + clean, "planted-editor -w"},
		{"a . entry, with arguments", ".:" + clean, "planted-editor -w"},
		{"an empty entry, with arguments", clean + ":", "planted-editor -w"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.RemoveAll(marker))
			t.Setenv("PATH", tc.path)
			t.Setenv("VISUAL", "")
			t.Setenv("EDITOR", tc.editor)
			out, err := runRootAll(t, "config", "--edit", "--file", path)
			require.Error(t, err, out)
			assert.NoFileExists(t, marker, "the editor in the working directory ran:\n%s", out)
			assert.Contains(t, err.Error(), "current directory")
		})
	}
}
