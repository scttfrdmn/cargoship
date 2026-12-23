//go:build unix

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/config"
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

// TestSetupAndEdit_RefuseWhenTheSearchSkipsTheWorkingDirectoryConfig pins
// #2709 review round 10, 2: a ./.cargoship.yaml the search skips (a link to
// someone else's file, or one others can write to) had setup and config
// --edit drop the warning and write a new ~/.cargoship.yaml, which every
// later search finds first. Both refuse now, exit 1, naming the file and
// why, and write nothing.
func TestSetupAndEdit_RefuseWhenTheSearchSkipsTheWorkingDirectoryConfig(t *testing.T) {
	plants := map[string]func(t *testing.T) string{
		// A link to a file root owns, as someone else may plant one.
		"a link to someone else's file": func(t *testing.T) string {
			t.Helper()
			const roots = "/etc/hosts"
			info, err := os.Stat(roots)
			if err != nil || os.Geteuid() == 0 || info.Sys().(*syscall.Stat_t).Uid != 0 {
				t.Skipf("needs %s owned by root, read by another user", roots)
			}
			link, err := filepath.Abs(".cargoship.yaml")
			require.NoError(t, err)
			require.NoError(t, os.Symlink(roots, link))
			return "owned by uid 0"
		},
		"a file others can write to": func(t *testing.T) string {
			t.Helper()
			p, err := filepath.Abs(".cargoship.yaml")
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(p, []byte(userConfig), 0o600))
			require.NoError(t, os.Chmod(p, 0o666))
			return "(mode 0666)"
		},
	}
	for name, plant := range plants {
		t.Run("setup, "+name, func(t *testing.T) {
			stubSetupAWS(t)
			home := isolatedHome(t)
			why := plant(t)

			err := runSetupWith(strings.NewReader(""), true, true, "")
			require.Error(t, err, "setup wrote another file")
			assert.ErrorIs(t, err, config.ErrSkippedConfig)
			assert.NotErrorIs(t, err, ErrUsage)
			assert.Equal(t, ExitError, ExitCode(err))
			assert.Contains(t, err.Error(), "skipping ")
			assert.Contains(t, err.Error(), why)
			_, err = os.Stat(filepath.Join(home, ".cargoship.yaml"))
			assert.True(t, os.IsNotExist(err), "setup wrote ~/.cargoship.yaml: %v", err)
		})

		t.Run("config --edit, "+name, func(t *testing.T) {
			home := isolatedHome(t)
			why := plant(t)
			got := filepath.Join(t.TempDir(), "edited")
			t.Setenv("EDITOR", writeRecordingEditor(t, got))
			t.Setenv("VISUAL", "")
			prev := configFile
			configFile = ""
			t.Cleanup(func() { configFile = prev })

			err := editConfig()
			require.Error(t, err, "config --edit opened another file")
			assert.ErrorIs(t, err, config.ErrSkippedConfig)
			assert.Equal(t, ExitError, ExitCode(err))
			assert.Contains(t, err.Error(), why)
			_, err = os.Stat(got)
			assert.True(t, os.IsNotExist(err), "the editor ran")
			_, err = os.Stat(filepath.Join(home, ".cargoship.yaml"))
			assert.True(t, os.IsNotExist(err), "config --edit created ~/.cargoship.yaml: %v", err)
		})
	}
}
