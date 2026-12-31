package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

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
			require.NoError(t, os.WriteFile(path, []byte(floored("aws:\n  region: us-west-2\n")), 0o600))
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

// TestConfigEdit_SaysOfALinkPutThereWhileTheEditorRuns pins #2709 review
// rounds 7 and 8, 1. config --edit's editor edits ./.cargoship.yaml itself,
// as v0.54.0's did. A link refused before the editor runs can be made while
// it runs, and the editor's save may then go into the file it links to.
// CargoShip can't stop that, but it says so, loudly, once the editor exits,
// and invalid or not, nothing is reported as saved.
func TestConfigEdit_SaysOfALinkPutThereWhileTheEditorRuns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in editor is a POSIX shell script")
	}
	for _, tc := range []struct {
		name, swap, want string
	}{
		{name: "a symbolic link", swap: "rm -f '%[1]s' && ln -s '%[2]s' '%[1]s'", want: "is a symbolic link"},
		{name: "a hard link", swap: "rm -f '%[1]s' && ln '%[2]s' '%[1]s'", want: "hard links"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unparseableConfigHome(t, "")
			t.Setenv("VISUAL", "")
			cwd, err := os.Getwd()
			require.NoError(t, err)
			path := filepath.Join(cwd, ".cargoship.yaml")
			require.NoError(t, os.WriteFile(path, []byte(floored("aws:\n  region: us-west-2\n")), 0o600))
			victim := filepath.Join(t.TempDir(), "victim.yaml")
			require.NoError(t, os.WriteFile(victim, []byte(floored("aws:\n  region: us-west-2\n")), 0o600))
			editor := filepath.Join(t.TempDir(), "editor.sh")
			script := "#!/bin/sh\n" + fmt.Sprintf(tc.swap, path, victim) + " && printf 'aws:\\n  region: eu-west-1\\n' > \"$1\"\n"
			require.NoError(t, os.WriteFile(editor, []byte(script), 0o700))
			t.Setenv("EDITOR", editor)

			out, err := runRootAll(t, "config", "--edit")
			require.Error(t, err, "a save through a link put there was taken: %s", out)
			assert.True(t, errors.Is(err, config.ErrLinkedConfig), "%v", err)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "became a link while you edited it, so your editor may have saved into the "+
				"file it links to; check that file")
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, out, "saved and validated successfully")
		})
	}
}

// TestConfigEdit_AnEditorThatReturnsAtOnceSavesIntoTheFile pins #2709
// review rounds 7 and 8, 1. Round 6's private copy threw away the edit of
// an editor that returns at once and saves later, as some do unless told to
// wait. The editor edits the file itself again, as v0.54.0's did, so that
// save lands in it, and the command warns that it checked the file before
// the save.
func TestConfigEdit_AnEditorThatReturnsAtOnceSavesIntoTheFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in editor is a POSIX shell script")
	}
	const original, edited = "aws:\n  region: us-west-2\n", "aws:\n  region: eu-west-1\n"
	path := unparseableConfigHome(t, original)
	t.Setenv("VISUAL", "")
	src := filepath.Join(t.TempDir(), "edited.yaml")
	require.NoError(t, os.WriteFile(src, []byte(edited), 0o600))
	editor := filepath.Join(t.TempDir(), "editor.sh")
	script := "#!/bin/sh\n( sleep 1 && cat '" + src + "' > \"$1\" ) </dev/null >/dev/null 2>&1 &\nexit 0\n"
	require.NoError(t, os.WriteFile(editor, []byte(script), 0o700))
	t.Setenv("EDITOR", editor)

	out, err := runRootAll(t, "config", "--edit")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Warning: the editor returned ")
	assert.Contains(t, out, "run cargoship config --validate once you have saved")
	// What the editor saves once it returns isn't checked, so the run
	// doesn't say the file was saved and validated.
	assert.NotContains(t, out, "Configuration saved and validated successfully", "the success line goes with no note")
	assert.Eventually(t, func() bool {
		got, err := os.ReadFile(path)
		return err == nil && string(got) == edited
	}, 20*time.Second, 50*time.Millisecond, "the save the editor made once it returned went nowhere")
}
