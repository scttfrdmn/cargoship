//go:build unix

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestInitConfig_SkipsAWorkingDirConfigOthersCanWrite pins #2709 for every
// command: a .cargoship.yaml in the working directory that its group or
// others can write to set the region of every command run there. It is
// skipped now, with one warning on stderr that names it and says why, and
// none of its settings is read. Made yours alone, it is read.
func TestInitConfig_SkipsAWorkingDirConfigOthersCanWrite(t *testing.T) {
	isolatedHome(t)
	p, err := filepath.Abs(".cargoship.yaml")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(p, []byte(floored("aws:\n  region: eu-west-9\n")), 0o600))
	require.NoError(t, os.Chmod(p, 0o666))
	viper.Reset()
	t.Cleanup(viper.Reset)

	stderr := captureStderr(t, initConfig)
	assert.Equal(t, 1, strings.Count(stderr, "Warning: "), stderr)
	assert.Contains(t, stderr, "Warning: skipping "+p+": ")
	assert.Contains(t, stderr, "(mode 0666)")
	assert.NotContains(t, stderr, "Using config file")
	assert.Empty(t, viper.GetString("aws.region"), "the skipped file set the region")

	require.NoError(t, os.Chmod(p, 0o600))
	viper.Reset()
	stderr = captureStderr(t, initConfig)
	assert.NotContains(t, stderr, "Warning: ")
	assert.Equal(t, "eu-west-9", viper.GetString("aws.region"))
}
