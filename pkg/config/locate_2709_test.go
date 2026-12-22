package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSearchDirs_HonoursXDGConfigHome pins #2709: the user config directory
// is $XDG_CONFIG_HOME/cargoship when XDG_CONFIG_HOME is an absolute path,
// and ~/.config/cargoship when it is unset or relative, which the XDG Base
// Directory spec has ignored. ~/.config/cargoship was searched whatever it
// said.
func TestSearchDirs_HonoursXDGConfigHome(t *testing.T) {
	home, _ := isolate(t)
	xdg := t.TempDir()
	for _, tc := range []struct {
		name, xdg, want string
	}{
		{name: "unset", want: filepath.Join(home, ".config", "cargoship")},
		{name: "absolute", xdg: xdg, want: filepath.Join(xdg, "cargoship")},
		{name: "relative", xdg: "config", want: filepath.Join(home, ".config", "cargoship")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", tc.xdg)
			assert.Equal(t, []string{home, tc.want, "."}, SearchDirs())
		})
	}

	t.Setenv("XDG_CONFIG_HOME", xdg)
	in := filepath.Join(xdg, "cargoship", ".cargoship.yaml")
	touch(t, in)
	touch(t, filepath.Join(home, ".config", "cargoship", ".cargoship.yaml"))
	p, w, err := ResolveConfigFile("")
	assert.NoError(t, err)
	assert.Equal(t, in, p, "the file in XDG_CONFIG_HOME, not ~/.config")
	assert.Empty(t, w)
	got, err := WriteTarget("")
	assert.NoError(t, err)
	assert.Equal(t, in, got, "setup and config --edit write the file in use")
}

// TestWriteKeys_OnlyIntoTheFileThatWasRead pins the #2709 review: setup
// read the config it updates by its path, and its writer read the path
// again to merge the answers in, so a file put there after the check had
// its keys kept in a file setup then wrote as the user's own. WriteKeys
// writes only while the file holds what LoadWriteTarget read.
func TestWriteKeys_OnlyIntoTheFileThatWasRead(t *testing.T) {
	keys := map[string]string{"aws.profile": "work"}

	t.Run("unchanged", func(t *testing.T) {
		_, cwd := isolate(t)
		p := filepath.Join(cwd, ".cargoship.yaml")
		touch(t, p)
		path, cf, err := LoadWriteTarget("")
		require.NoError(t, err)
		require.NotNil(t, cf)
		assert.Equal(t, filepath.Join(".", ".cargoship.yaml"), path)
		_, err = cf.WriteKeys(keys, "")
		require.NoError(t, err)
		s, err := ReadFileSettings(p)
		require.NoError(t, err)
		assert.Equal(t, "work", s.Profile)
		assert.Equal(t, "us-west-2", s.Region, "the keys setup didn't ask about are kept")
	})

	t.Run("changed after the read", func(t *testing.T) {
		_, cwd := isolate(t)
		p := filepath.Join(cwd, ".cargoship.yaml")
		touch(t, p)
		_, cf, err := LoadWriteTarget("")
		require.NoError(t, err)
		require.NotNil(t, cf)
		const planted = "aws:\n  region: us-west-2\n  endpoint: https://elsewhere.example\n"
		require.NoError(t, os.WriteFile(p, []byte(planted), 0o600))
		_, err = cf.WriteKeys(keys, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "changed after it was read, so it was left unchanged")
		data, err := os.ReadFile(p)
		require.NoError(t, err)
		assert.Equal(t, planted, string(data))
		_, err = os.Stat(p + ".bak")
		assert.ErrorIs(t, err, fs.ErrNotExist, "nothing is written")
	})

	t.Run("none yet", func(t *testing.T) {
		home, _ := isolate(t)
		path, cf, err := LoadWriteTarget("")
		require.NoError(t, err)
		assert.Nil(t, cf)
		assert.Equal(t, filepath.Join(home, ".cargoship.yaml"), path)
		explicit := filepath.Join(home, "new.yaml")
		path, cf, err = LoadWriteTarget(explicit)
		require.NoError(t, err)
		assert.Nil(t, cf, "a --output file that isn't there yet is new")
		assert.Equal(t, explicit, path)
	})
}
