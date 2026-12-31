//go:build unix

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfigEdit_RunsAValueWithShellSyntaxThroughTheShell pins #2892 review
// round 9: a one-word value with shell syntax (~/bin/x, $HOME/bin/x) was
// looked up as it is, a path relative to the working directory, so it was
// refused when nothing was there by that name, and a file planted there,
// under a directory named ~ or $HOME, was run. git runs such a value through
// the shell, which expands it (prepare_shell_cmd), and config --edit does
// now, with the PATH it runs every editor with. An absolute path found as a
// whole still runs as the program it names, as v0.55.0 ran it, even with
// ( ) in it, which the shell would read as its own.
func TestConfigEdit_RunsAValueWithShellSyntaxThroughTheShell(t *testing.T) {
	isolatedHome(t)
	home := wordSafeDir(t)
	t.Setenv("HOME", home)
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	require.NoError(t, os.WriteFile(path, []byte(floored("aws:\n  region: eu-west-1\n")), 0o600))
	good, planted := filepath.Join(t.TempDir(), "good-ran"), filepath.Join(t.TempDir(), "planted-ran")
	require.NoError(t, os.Mkdir(filepath.Join(home, "bin"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, "bin", "x"),
		[]byte("#!/bin/sh\nprintf '%s\\n' \"$1\" > "+shellQuote(good)+"\n"), 0o755))
	// An absolute path with ( ) and spaces in it, run as the program it names,
	// as v0.55.0 ran it: the shell would read ( ) as its own.
	parens := filepath.Join(home, "My (beta) Editor", "x")
	require.NoError(t, os.Mkdir(filepath.Dir(parens), 0o700))
	require.NoError(t, os.WriteFile(parens,
		[]byte("#!/bin/sh\nprintf '%s\\n' \"$1\" > "+shellQuote(good)+"\n"), 0o755))
	cwd, err := os.Getwd()
	require.NoError(t, err)

	for _, tc := range []struct {
		name, editor string
		// plant is whether the working directory holds ~/bin/x and
		// $HOME/bin/x, under directories named so.
		plant bool
	}{
		{name: "~/bin/x", editor: "~/bin/x"},
		{name: "$HOME/bin/x", editor: "$HOME/bin/x"},
		{name: "${HOME}/bin/x", editor: "${HOME}/bin/x"},
		{name: "~/bin/x, one planted in the working directory", editor: "~/bin/x", plant: true},
		{name: "$HOME/bin/x, one planted in the working directory", editor: "$HOME/bin/x", plant: true},
		{name: "an absolute path with ( ) and spaces in it", editor: parens},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.RemoveAll(good))
			require.NoError(t, os.RemoveAll(planted))
			for _, top := range []string{"~", "$HOME"} {
				require.NoError(t, os.RemoveAll(filepath.Join(cwd, top)))
				if !tc.plant {
					continue
				}
				require.NoError(t, os.MkdirAll(filepath.Join(cwd, top, "bin"), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(cwd, top, "bin", "x"),
					[]byte("#!/bin/sh\necho ran > "+shellQuote(planted)+"\n"), 0o755))
			}
			t.Setenv("PATH", "/usr/bin:/bin")
			t.Setenv("VISUAL", "")
			t.Setenv("EDITOR", tc.editor)

			out, err := runRootAll(t, "config", "--edit", "--file", path)
			assert.NoFileExists(t, planted, "the editor planted in the working directory ran:\n%s", out)
			require.NoError(t, err, out)
			got, rerr := os.ReadFile(good)
			require.NoError(t, rerr, "the shell didn't run the editor it expands to:\n%s", out)
			assert.Equal(t, path+"\n", string(got))
		})
	}
}
