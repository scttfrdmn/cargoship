//go:build unix

package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoadConfigFile_AWorkingDirConfigOfYoursThatCantBeOpened pins the
// #2709 review: a ./.cargoship.yaml the user owns, but can't open (mode
// 0200), was skipped with a warning, as one whose owner couldn't be
// checked. Every reader failed on it before #2709, with
// ErrUnreadableConfig (#1349), and it does again: a
// security.require_encryption in it was dropped, and config --validate
// said it was fine. Its owner and mode are checked by its path then, and
// one that fails them is still skipped.
func TestLoadConfigFile_AWorkingDirConfigOfYoursThatCantBeOpened(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a file whatever its mode")
	}
	const encrypted = "security:\n  require_encryption: true\n" + FloorLine + "\n"

	// requireUnreadable checks that the search finds p, and every reader
	// fails on it.
	requireUnreadable := func(t *testing.T, p string) {
		t.Helper()
		cf, w, err := LoadConfigFile("")
		require.NoError(t, err)
		require.NotNil(t, cf, "the file was skipped")
		assert.Empty(t, w)
		assert.Equal(t, p, cf.Path)
		assert.ErrorIs(t, cf.Err, fs.ErrPermission)
		assert.ErrorIs(t, CheckConfigFile(""), ErrUnreadableConfig, "config --validate and the commands read it")
		_, err = LoadFileSettings("")
		assert.Error(t, err)
		got, w, err := ResolveConfigFile("")
		require.NoError(t, err)
		assert.Equal(t, p, got)
		assert.Empty(t, w)
	}

	t.Run("a file of yours", func(t *testing.T) {
		_, cwd := isolate(t)
		plantConfig(t, filepath.Join(cwd, cwdConfigSuffix), encrypted, 0o200)
		requireUnreadable(t, filepath.Join(".", cwdConfigSuffix))
	})

	t.Run("a symbolic link of yours to a file of yours", func(t *testing.T) {
		home, cwd := isolate(t)
		target := filepath.Join(home, "victim.yaml")
		plantConfig(t, target, encrypted, 0o200)
		require.NoError(t, os.Symlink(target, filepath.Join(cwd, cwdConfigSuffix)))
		requireUnreadable(t, filepath.Join(".", cwdConfigSuffix))
	})

	t.Run("a file others can write to is skipped", func(t *testing.T) {
		_, cwd := isolate(t)
		plantConfig(t, filepath.Join(cwd, cwdConfigSuffix), encrypted, 0o222)
		cf, w, err := LoadConfigFile("")
		require.NoError(t, err)
		assert.Nil(t, cf)
		assert.Contains(t, w, "others can write to it (mode 0222)")
		assert.NoError(t, CheckConfigFile(""))
	})
}
