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

// TestSetupAndEdit_DontWriteALinkInTheWorkingDirectory pins the #2709
// review for the commands that write the config: a ./.cargoship.yaml that
// is a symbolic link, someone else's or your own, to a file of yours had
// setup merge its answers into that file, and config --edit open it in the
// editor. Both refuse now, naming the link, and leave the file unchanged.
func TestSetupAndEdit_DontWriteALinkInTheWorkingDirectory(t *testing.T) {
	// plantLink puts a symbolic link at ./.cargoship.yaml to a config file
	// in home, and returns the file.
	plantLink := func(t *testing.T, home string) string {
		t.Helper()
		target := filepath.Join(home, "victim.yaml")
		require.NoError(t, os.WriteFile(target, []byte(userConfig), 0o600))
		link, err := filepath.Abs(".cargoship.yaml")
		require.NoError(t, err)
		require.NoError(t, os.Symlink(target, link))
		return target
	}

	t.Run("setup", func(t *testing.T) {
		stubSetupAWS(t)
		target := plantLink(t, isolatedHome(t))

		err := runSetupWith(strings.NewReader(""), true, true, "")
		require.Error(t, err, "setup wrote through the link")
		assert.Contains(t, err.Error(), "is a symbolic link")
		assert.NotErrorIs(t, err, ErrUsage)
		data, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, userConfig, string(data), "setup wrote the file the link points to")
		_, err = os.Stat(target + ".bak")
		assert.True(t, os.IsNotExist(err), "setup backed up the file the link points to")
	})

	t.Run("config --edit", func(t *testing.T) {
		plantLink(t, isolatedHome(t))
		got := filepath.Join(t.TempDir(), "edited")
		t.Setenv("EDITOR", writeRecordingEditor(t, got))
		t.Setenv("VISUAL", "")
		prev := configFile
		configFile = ""
		t.Cleanup(func() { configFile = prev })

		err := editConfig()
		require.Error(t, err, "config --edit opened the link")
		assert.Contains(t, err.Error(), "is a symbolic link")
		assert.NotErrorIs(t, err, ErrUsage)
		_, err = os.Stat(got)
		assert.True(t, os.IsNotExist(err), "the editor ran on the link")
	})
}
