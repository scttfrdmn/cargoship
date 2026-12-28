//go:build unix

package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfigEdit_ARefusedEditorCreatesNoConfig pins #2892 review round 5:
// with no config file, config --edit wrote ~/.cargoship.yaml from the
// example before it found and checked the editor, so each refusal said
// "Creating new configuration file", exited 1, and left the unedited example
// for every later command to read. The editor is found and checked first
// now, and a refusal creates nothing. Since review round 7 those are an
// editor not found on the PATH it runs with (a one-word one found only in the
// working directory), a command whose lookup failed (cmd.Err), and a batch
// file on Windows given a path cmd.exe would misread.
func TestConfigEdit_ARefusedEditorCreatesNoConfig(t *testing.T) {
	clean := os.Getenv("PATH")
	for _, tc := range []struct {
		name, path, editor string
		unset              bool
	}{
		{name: "an editor found only in the working directory", path: ".:" + clean, editor: "planted-editor"},
		{name: "an editor found only there, an empty PATH", path: "", editor: "planted-editor"},
		{name: "an editor found only there, PATH unset", unset: true, editor: "planted-editor"},
		{name: "an editor found only there, only relative entries", path: ".::sub", editor: "planted-editor"},
		{name: "an editor found nowhere, by its path", path: clean, editor: "{abs}-missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := isolatedHome(t)
			cwd, err := os.Getwd()
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(cwd, "planted-editor"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
			abs := filepath.Join(wordSafeDir(t), "good-editor")
			require.NoError(t, os.WriteFile(abs, []byte("#!/bin/sh\nexit 0\n"), 0o755))
			t.Setenv("PATH", tc.path)
			if tc.unset {
				require.NoError(t, os.Unsetenv("PATH"))
			}
			t.Setenv("VISUAL", "")
			t.Setenv("EDITOR", strings.ReplaceAll(tc.editor, "{abs}", abs))

			out, err := runRootAll(t, "config", "--edit")
			require.Error(t, err, out)
			assert.Contains(t, err.Error(), "editor not run")
			assert.NoFileExists(t, filepath.Join(home, ".cargoship.yaml"), "a refused editor left the example config:\n%s", out)
			assert.NotContains(t, out, "Creating new configuration file")
		})
	}

	// On Windows, a batch file given a path cmd.exe would read as its own.
	t.Run("a batch file on Windows, on a path holding &", func(t *testing.T) {
		isolatedHome(t)
		dir := filepath.Join(t.TempDir(), "R&D")
		require.NoError(t, os.Mkdir(dir, 0o700))
		target := filepath.Join(dir, "cargoship.yaml")
		editor := filepath.Join(wordSafeDir(t), "code.cmd")
		require.NoError(t, os.WriteFile(editor, []byte("#!/bin/sh\nexit 0\n"), 0o755))
		t.Setenv("VISUAL", "")
		t.Setenv("EDITOR", editor)
		prev := configFile
		configFile = target
		t.Cleanup(func() { configFile = prev })

		out := captureStdout(t, func() {
			err := editConfigOn("windows", exec.Command)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "cmd.exe")
		})
		assert.NoFileExists(t, target, "a refused editor left the example config:\n%s", out)
		assert.NotContains(t, out, "Creating new configuration file")
	})

	// #2892 review round 6: exec.Command looks a bare name up itself, and
	// keeps what went wrong in cmd.Err, which only cmd.Run returned, after
	// the example was created. On Windows the first word of a split command
	// line (code --wait) is looked up so, found only in the working
	// directory (exec.ErrDot) or nowhere; here a command whose lookup failed
	// stands in for it.
	for _, lookupErr := range []error{exec.ErrDot, exec.ErrNotFound} {
		t.Run("an editor whose command's lookup failed: "+lookupErr.Error(), func(t *testing.T) {
			isolatedHome(t)
			target := filepath.Join(t.TempDir(), "cargoship.yaml")
			editor := filepath.Join(wordSafeDir(t), "good-editor")
			require.NoError(t, os.WriteFile(editor, []byte("#!/bin/sh\nexit 0\n"), 0o755))
			t.Setenv("VISUAL", "")
			t.Setenv("EDITOR", editor+" --wait")
			prev := configFile
			configFile = target
			t.Cleanup(func() { configFile = prev })
			lookupFailed := func(name string, arg ...string) *exec.Cmd {
				c := exec.Command(name, arg...)
				c.Err = &exec.Error{Name: name, Err: lookupErr}
				return c
			}

			var err error
			out := captureStdout(t, func() { err = editConfigOn(runtime.GOOS, lookupFailed) })
			require.Error(t, err, out)
			assert.Contains(t, err.Error(), "editor not run")
			assert.ErrorIs(t, err, lookupErr)
			assert.NoFileExists(t, target, "a refused editor left the example config:\n%s", out)
			assert.NotContains(t, out, "Creating new configuration file")
		})
	}
}
