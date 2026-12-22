package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pinnedConfig2709 is the config file a run pins, in these tests, and
// swappedConfig2709 the one put at its path after: other settings, and a
// magika.timeout every command refuses (CheckConfigFile).
const (
	pinnedConfig2709  = "aws:\n  region: eu-north-1\nsecurity:\n  require_encryption: true\n"
	swappedConfig2709 = "aws:\n  region: us-west-2\nsecurity:\n  require_encryption: false\nmagika:\n  timeout: 0s\n"
)

// swapConfig2709 moves the file at p aside and puts one holding data at p.
func swapConfig2709(t *testing.T, p, data string) {
	t.Helper()
	require.NoError(t, os.Rename(p, p+".aside"))
	require.NoError(t, os.WriteFile(p, []byte(data), 0o600))
}

// TestPinConfigFile_EveryReaderReadsTheFileTheRunLoaded pins #2709 review
// round 4: each reader of the config file searched and opened it again, so
// within one run a file put at the path after the first read was read by
// the readers after it: viper's settings from one file, and
// security.require_encryption from another. With the run's file pinned
// (PinConfigFile), every reader reads the bytes the pin read, until
// UnpinConfigFile.
func TestPinConfigFile_EveryReaderReadsTheFileTheRunLoaded(t *testing.T) {
	_, cwd := isolate(t)
	t.Cleanup(UnpinConfigFile)
	p := filepath.Join(cwd, ".cargoship.yaml")
	require.NoError(t, os.WriteFile(p, []byte(pinnedConfig2709), 0o600))

	cf, warning, err := PinConfigFile("")
	require.NoError(t, err)
	require.Empty(t, warning)
	require.NotNil(t, cf)
	require.Equal(t, pinnedConfig2709, string(cf.Data))

	swapConfig2709(t, p, swappedConfig2709)

	got, _, err := LoadConfigFile("")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, pinnedConfig2709, string(got.Data), "LoadConfigFile read the file put at the path")

	s, err := LoadFileSettings("")
	require.NoError(t, err)
	assert.True(t, s.RequireEncryption, "LoadFileSettings read the file put at the path")
	assert.Equal(t, "eu-north-1", s.Region)

	assert.NoError(t, CheckConfigFile(""), "CheckConfigFile read the file put at the path")

	m := NewManager()
	require.NoError(t, m.ReadConfig(""))
	assert.Equal(t, "eu-north-1", m.GetConfig().AWS.Region, "Manager.ReadConfig read the file put at the path")

	_, wcf, err := LoadWriteTarget("")
	require.NoError(t, err)
	require.NotNil(t, wcf)
	assert.Equal(t, pinnedConfig2709, string(wcf.Data), "LoadWriteTarget read the file put at the path")

	// Unpinned, each reads the path again.
	UnpinConfigFile()
	s, err = LoadFileSettings("")
	require.NoError(t, err)
	assert.False(t, s.RequireEncryption)
	assert.ErrorIs(t, CheckConfigFile(""), ErrUnreadableConfig)
}

// TestPinConfigFile_IsOfOneSearch pins #2709 review round 4: the pin is of
// the search it made, the path named, the working directory, the home
// directory and XDG_CONFIG_HOME. A search of another is made, and a failed
// search pins nothing.
func TestPinConfigFile_IsOfOneSearch(t *testing.T) {
	t.Run("another working directory", func(t *testing.T) {
		_, cwd := isolate(t)
		t.Cleanup(UnpinConfigFile)
		require.NoError(t, os.WriteFile(filepath.Join(cwd, ".cargoship.yaml"), []byte(pinnedConfig2709), 0o600))
		_, _, err := PinConfigFile("")
		require.NoError(t, err)

		other := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(other, ".cargoship.yaml"), []byte(swappedConfig2709), 0o600))
		t.Chdir(other)
		cf, _, err := LoadConfigFile("")
		require.NoError(t, err)
		require.NotNil(t, cf)
		assert.Equal(t, swappedConfig2709, string(cf.Data))
	})

	t.Run("another home directory", func(t *testing.T) {
		home, _ := isolate(t)
		t.Cleanup(UnpinConfigFile)
		require.NoError(t, os.WriteFile(filepath.Join(home, ".cargoship.yaml"), []byte(pinnedConfig2709), 0o600))
		_, _, err := PinConfigFile("")
		require.NoError(t, err)

		other := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(other, ".cargoship.yaml"), []byte(swappedConfig2709), 0o600))
		t.Setenv("HOME", other)
		t.Setenv("USERPROFILE", other)
		cf, _, err := LoadConfigFile("")
		require.NoError(t, err)
		require.NotNil(t, cf)
		assert.Equal(t, swappedConfig2709, string(cf.Data))
	})

	t.Run("a path named", func(t *testing.T) {
		_, cwd := isolate(t)
		t.Cleanup(UnpinConfigFile)
		require.NoError(t, os.WriteFile(filepath.Join(cwd, ".cargoship.yaml"), []byte(pinnedConfig2709), 0o600))
		_, _, err := PinConfigFile("")
		require.NoError(t, err)

		named := filepath.Join(t.TempDir(), "named.yaml")
		require.NoError(t, os.WriteFile(named, []byte(swappedConfig2709), 0o600))
		cf, _, err := LoadConfigFile(named)
		require.NoError(t, err)
		require.NotNil(t, cf)
		assert.Equal(t, swappedConfig2709, string(cf.Data))
	})

	t.Run("no file", func(t *testing.T) {
		_, cwd := isolate(t)
		t.Cleanup(UnpinConfigFile)
		cf, _, err := PinConfigFile("")
		require.NoError(t, err)
		require.Nil(t, cf)

		// One put at the path within the run is not read by it.
		require.NoError(t, os.WriteFile(filepath.Join(cwd, ".cargoship.yaml"), []byte(swappedConfig2709), 0o600))
		cf, _, err = LoadConfigFile("")
		require.NoError(t, err)
		assert.Nil(t, cf, "a reader read a config file put at the path after the run found none")
	})

	t.Run("a search that fails", func(t *testing.T) {
		_, cwd := isolate(t)
		t.Cleanup(UnpinConfigFile)
		p := filepath.Join(cwd, ".cargoship.yaml")
		require.NoError(t, os.WriteFile(p, []byte(pinnedConfig2709), 0o600))
		_, _, err := PinConfigFile("")
		require.NoError(t, err)

		_, _, err = PinConfigFile("cargoship.toml")
		require.ErrorIs(t, err, ErrUnsupportedConfigFormat)
		swapConfig2709(t, p, swappedConfig2709)
		cf, _, err := LoadConfigFile("")
		require.NoError(t, err)
		require.NotNil(t, cf)
		assert.Equal(t, swappedConfig2709, string(cf.Data), "a failed search left the pin before it")
	})
}

// TestPinConfigFile_AWriteUnpins pins #2709 review round 4: a command that
// writes the config file (setup) reads what it wrote, not the pinned file.
func TestPinConfigFile_AWriteUnpins(t *testing.T) {
	home, _ := isolate(t)
	t.Cleanup(UnpinConfigFile)
	p := filepath.Join(home, ".cargoship.yaml")
	require.NoError(t, os.WriteFile(p, []byte(pinnedConfig2709), 0o600))
	_, _, err := PinConfigFile("")
	require.NoError(t, err)

	_, err = WriteConfigKeys(p, map[string]string{"aws.region": "ap-south-1"}, "")
	require.NoError(t, err)
	s, err := LoadFileSettings("")
	require.NoError(t, err)
	assert.Equal(t, "ap-south-1", s.Region, "a reader after a write read the pinned file")
}
