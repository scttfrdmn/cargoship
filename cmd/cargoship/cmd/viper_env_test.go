package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

// TestInitConfig_EnvironmentSetsNoKey pins #1256: the root's leftover
// viper.AutomaticEnv() let an environment variable named after a config key
// shadow the file. With MAGIKA set to anything, the config file's magika:
// block read as that string, failed to decode, and Magika was silently off.
func TestInitConfig_EnvironmentSetsNoKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(home, ".cargoship.yaml"),
		[]byte(floored("magika:\n  enabled: true\n  batch_size: 7\n")), 0o600))
	t.Setenv("MAGIKA", "off")
	viper.Reset()
	t.Cleanup(viper.Reset)

	initConfig()
	m := magikaConfigFromViper()
	require.NotNil(t, m, "the MAGIKA environment variable shadowed the config file's magika block")
	require.True(t, m.Enabled)
	require.Equal(t, 7, m.BatchSize)
}
