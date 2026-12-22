package cmd

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/config"
)

// editPinnedRun2709 isolates the test and makes path the file the run's
// initConfig pins, as the root's --config would, were it enabled: cfgFile is
// path.
func editPinnedRun2709(t *testing.T) string {
	t.Helper()
	unparseableConfigHome(t, "")
	path := filepath.Join(t.TempDir(), "c.yaml")
	prevCfg, prevFile := cfgFile, configFile
	cfgFile = path
	t.Cleanup(func() { cfgFile, configFile = prevCfg, prevFile })
	viper.Reset()
	t.Cleanup(viper.Reset)
	t.Cleanup(config.UnpinConfigFile)
	t.Setenv("VISUAL", "")
	return path
}

// TestConfigEdit_ChecksWhatTheEditorSaved pins #2709 review round 5: config
// --edit checked the file through LoadConfigFile, which, with the file the
// run pinned (initConfig), returned the bytes as they were before the
// editor ran. A save that every later command refuses passed, exit 0.
func TestConfigEdit_ChecksWhatTheEditorSaved(t *testing.T) {
	for _, tc := range []struct{ name, saved string }{
		{"unparseable YAML", "aws: [broken\n"},
		{"a magika.timeout of 0s", "magika:\n  timeout: 0s\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := editPinnedRun2709(t)
			require.NoError(t, os.WriteFile(path, []byte("aws:\n  region: us-west-2\n"), 0o600))
			t.Setenv("EDITOR", writeEditor(t, tc.saved))

			out, err := runRoot(t, "config", "--edit", "--file", path)
			require.Error(t, err, "the save was checked as the file was before the editor ran: %s", out)
			assert.Contains(t, err.Error(), "is not valid")
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		})
	}
}

// TestConfigEdit_ChecksTheFileItCreated pins #2709 review round 5: with no
// file at the path when the run pinned it, config --edit creates the
// example there, and checked the pin, the file absent, so it refused the
// example it had just written.
func TestConfigEdit_ChecksTheFileItCreated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in editor is a POSIX shell script")
	}
	path := editPinnedRun2709(t)
	editor := filepath.Join(t.TempDir(), "editor.sh")
	require.NoError(t, os.WriteFile(editor, []byte("#!/bin/sh\nexit 0\n"), 0o700)) // saves nothing
	t.Setenv("EDITOR", editor)

	out, err := runRoot(t, "config", "--edit", "--file", path)
	require.NoError(t, err, "the example config --edit created was refused: %s", out)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, config.GenerateExampleConfig(), string(data))
}
