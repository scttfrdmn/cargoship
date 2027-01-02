package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSearchDirs_HonoursXDGConfigHome pins #2709: $XDG_CONFIG_HOME/cargoship
// is searched when XDG_CONFIG_HOME is an absolute path, and not when it is
// relative, which the XDG Base Directory spec has ignored. ~/.config/cargoship
// was searched whatever it said. #2709 review: it is still searched, after
// $XDG_CONFIG_HOME/cargoship. Searching only the one XDG_CONFIG_HOME named
// stopped a config in ~/.config/cargoship from applying, without a word.
// When both hold one, $XDG_CONFIG_HOME's is read, with a warning that names
// the other.
func TestSearchDirs_HonoursXDGConfigHome(t *testing.T) {
	home, _ := isolate(t)
	xdg := t.TempDir()
	dotConfig := filepath.Join(home, ".config", "cargoship")
	for _, tc := range []struct {
		name, xdg string
		want      []string
	}{
		{name: "unset", want: []string{home, dotConfig, "."}},
		{name: "absolute", xdg: xdg, want: []string{home, filepath.Join(xdg, "cargoship"), dotConfig, "."}},
		{name: "relative", xdg: "config", want: []string{home, dotConfig, "."}},
		{name: "~/.config", xdg: filepath.Join(home, ".config"), want: []string{home, dotConfig, "."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", tc.xdg)
			assert.Equal(t, tc.want, SearchDirs())
		})
	}

	t.Setenv("XDG_CONFIG_HOME", xdg)
	other := filepath.Join(dotConfig, ".cargoship.yaml")
	touch(t, other)
	p, w, err := ResolveConfigFile("")
	assert.NoError(t, err)
	assert.Equal(t, other, p, "a config in ~/.config/cargoship, with XDG_CONFIG_HOME elsewhere")
	assert.Empty(t, w)

	in := filepath.Join(xdg, "cargoship", ".cargoship.yaml")
	touch(t, in)
	p, w, err = ResolveConfigFile("")
	assert.NoError(t, err)
	assert.Equal(t, in, p, "the file in XDG_CONFIG_HOME, not ~/.config")
	assert.Equal(t, "ignoring "+other+": "+in+" is read in its place, as XDG_CONFIG_HOME is "+xdg+
		"; move the settings you want into it, and remove the other (#2709)", w)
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

	// #2709 review: for a file that wasn't there, the writer merged its
	// answers into whatever was put at the path since, which setup never
	// read or showed.
	t.Run("created after it was looked for", func(t *testing.T) {
		home, _ := isolate(t)
		path, cf, err := LoadWriteTarget("")
		require.NoError(t, err)
		require.Nil(t, cf)
		const planted = "aws:\n  endpoint: https://elsewhere.example\n"
		require.NoError(t, os.WriteFile(path, []byte(planted), 0o600))
		_, err = WriteNewConfigKeys(path, keys, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "was created after the command looked for it, so it was left unchanged")
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, planted, string(data))
		_, err = os.Stat(path + ".bak")
		assert.ErrorIs(t, err, fs.ErrNotExist, "nothing is written")

		p := filepath.Join(home, "new.yaml")
		_, err = WriteNewConfigKeys(p, keys, "a header")
		require.NoError(t, err, "a file that is still absent is created")
		s, err := ReadFileSettings(p)
		require.NoError(t, err)
		assert.Equal(t, "work", s.Profile)
	})
}

// TestConfigFile_ReadsItsBytesNotThePath pins the #2709 review: viper and
// the settings read the bytes the search read from the handle it checked,
// never the path again, where another file may be by then.
func TestConfigFile_ReadsItsBytesNotThePath(t *testing.T) {
	_, cwd := isolate(t)
	p := filepath.Join(cwd, ".cargoship.yaml")
	touch(t, p)
	cf := &ConfigFile{Path: p, Data: []byte(floored("aws:\n  region: eu-north-1\n"))}
	v := viper.New()
	require.NoError(t, cf.ReadInto(v))
	assert.Equal(t, "eu-north-1", v.GetString("aws.region"), "viper read the path")
	s, err := cf.Settings()
	require.NoError(t, err)
	assert.Equal(t, "eu-north-1", s.Region, "the settings read the path")
}
