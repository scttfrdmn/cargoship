package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pinnedConfig2709 is the config file a run pins, in these tests, and
// swappedConfig2709 the one put at its path after: other settings, and a
// magika.timeout every command refuses (CheckConfigFile). Both are for this
// release (FloorLine, #3166), so the swapped one is refused for its timeout.
const (
	pinnedConfig2709  = "aws:\n  region: eu-north-1\nsecurity:\n  require_encryption: true\n" + FloorLine + "\n"
	swappedConfig2709 = "aws:\n  region: us-west-2\nsecurity:\n  require_encryption: false\nmagika:\n  timeout: 0s\n" +
		FloorLine + "\n"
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

// TestPinConfigFile_AWriteUnpins pins #2709 review rounds 4 and 5: a command
// that writes the config file reads what it wrote, not the pinned file, by
// each writer of pkg/config: setup's two (WriteKeys for a file it read,
// WriteNewConfigKeys for one it found absent), WriteConfigKeys,
// WriteConfigSections, and Manager.SaveConfig.
func TestPinConfigFile_AWriteUnpins(t *testing.T) {
	keys := map[string]string{"aws.region": "ap-south-1"}
	for _, tc := range []struct {
		name string
		// absent is whether no file is there when the run pins it.
		absent bool
		write  func(t *testing.T, p string) error
		// unread is whether the writer writes keys CargoShip doesn't read,
		// which the reader then refuses (#3171).
		unread bool
	}{
		{name: "WriteKeys, setup's for a file it read", write: func(t *testing.T, p string) error {
			_, cf, err := LoadWriteTarget("")
			require.NoError(t, err)
			require.NotNil(t, cf)
			_, err = cf.WriteKeys(keys, "")
			return err
		}},
		{name: "WriteNewConfigKeys, setup's for a file it found absent", absent: true, write: func(t *testing.T, p string) error {
			_, err := WriteNewConfigKeys(p, keys, "")
			return err
		}},
		{name: "WriteConfigKeys", write: func(t *testing.T, p string) error {
			_, err := WriteConfigKeys(p, keys, "")
			return err
		}},
		{name: "WriteConfigSections", write: func(t *testing.T, p string) error {
			cfg := &Config{AWS: AWSConfig{Region: "ap-south-1"}}
			_, err := WriteConfigSections(p, cfg, []string{"aws"})
			return err
		}, unread: true},
		// #2709 review round 6, 2.
		{name: "ConfigEdit.Finish, config --edit's", write: func(t *testing.T, p string) error {
			e, err := StartConfigEdit("", "")
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(e.Path, []byte(floored("aws:\n  region: ap-south-1\n")), 0o600))
			_, err = e.Finish(time.Minute)
			return err
		}},
		{name: "Manager.SaveConfig", write: func(t *testing.T, p string) error {
			m := NewManager()
			require.NoError(t, m.ReadConfig(""))
			m.GetConfig().AWS.Region = "ap-south-1"
			return m.SaveConfig(p)
		}, unread: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, _ := isolate(t)
			t.Cleanup(UnpinConfigFile)
			p := filepath.Join(home, ".cargoship.yaml")
			if !tc.absent {
				require.NoError(t, os.WriteFile(p, []byte(pinnedConfig2709), 0o600))
			}
			_, _, err := PinConfigFile("")
			require.NoError(t, err)

			require.NoError(t, tc.write(t, p))
			s, err := LoadFileSettings("")
			if tc.unread {
				// #3171: this writer writes keys CargoShip doesn't read, which
				// the pinned file doesn't set, so the refusal naming one shows
				// the reader read what was written.
				require.ErrorContains(t, err, "aws.max_retries", "a reader after a write read the pinned file")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "ap-south-1", s.Region, "a reader after a write read the pinned file")
		})
	}
}
