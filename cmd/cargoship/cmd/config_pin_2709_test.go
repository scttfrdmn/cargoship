package cmd

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/config"
)

// The config file of these tests, and the one put at its path within the
// run: another region, security.require_encryption off, and a
// magika.timeout every command refuses (refuseUnreadableConfig).
const (
	runConfig2709     = "aws:\n  region: eu-north-1\nsecurity:\n  require_encryption: true\n"
	swappedConfig2709 = "aws:\n  region: us-west-2\nsecurity:\n  require_encryption: false\nmagika:\n  timeout: 0s\n"
)

var (
	afterInitConfig2709 func()
	afterInitOnce2709   sync.Once
)

// afterInitConfig runs f in each run of a command, after initConfig and
// before the command, while the test runs.
func afterInitConfig(t *testing.T, f func()) {
	t.Helper()
	afterInitOnce2709.Do(func() {
		cobra.OnInitialize(func() {
			if afterInitConfig2709 != nil {
				afterInitConfig2709()
			}
		})
	})
	afterInitConfig2709 = f
	t.Cleanup(func() { afterInitConfig2709 = nil })
}

// runConfigInCwd2709 isolates the test (unparseableConfigHome) and writes
// runConfig2709 to the working directory, returning its path.
func runConfigInCwd2709(t *testing.T) string {
	t.Helper()
	unparseableConfigHome(t, "")
	cwd, err := os.Getwd()
	require.NoError(t, err)
	p := filepath.Join(cwd, ".cargoship.yaml")
	require.NoError(t, os.WriteFile(p, []byte(floored(runConfig2709)), 0o600))
	viper.Reset()
	t.Cleanup(viper.Reset)
	t.Cleanup(config.UnpinConfigFile)
	return p
}

// swapConfig moves the file at p aside and puts swappedConfig2709 at p.
func swapConfig(t *testing.T, p string) {
	t.Helper()
	require.NoError(t, os.Rename(p, p+".aside"))
	require.NoError(t, os.WriteFile(p, []byte(floored(swappedConfig2709)), 0o600))
}

// TestInitConfig_EveryReaderOfTheRunReadsOneFile pins #2709 review round 4:
// each reader of the config file searched and opened it again, so a file put
// at the path after initConfig read it was read by the readers after it:
// viper's settings from one file, and security.require_encryption, and the
// check that the file can be read, from another. Every reader of a run now
// reads the file initConfig read.
func TestInitConfig_EveryReaderOfTheRunReadsOneFile(t *testing.T) {
	p := runConfigInCwd2709(t)
	captureStderr(t, initConfig)
	swapConfig(t, p)

	assert.Equal(t, "eu-north-1", viper.GetString("aws.region"))
	s := userSettings()
	assert.True(t, s.RequireEncryption, "userSettings read the file put at the path")
	assert.Equal(t, "eu-north-1", s.Region)
	assert.NoError(t, config.CheckConfigFile(cfgFile), "CheckConfigFile read the file put at the path")
	m := config.NewManager()
	require.NoError(t, m.ReadConfig(cfgFile))
	assert.Equal(t, "eu-north-1", m.GetConfig().AWS.Region, "Manager.ReadConfig read the file put at the path")
}

// TestRun_AConfigFileSwappedMidRunIsNotRead pins #2709 review round 4 end to
// end: with the file swapped after initConfig, upload's check that the file
// can be read refused the run for the file put at the path (its
// magika.timeout), and its security.require_encryption was the swapped
// file's. Now both are the file initConfig read: upload refuses for want of
// a KMS key. The run's end ends the pin, so the next run reads the path.
func TestRun_AConfigFileSwappedMidRunIsNotRead(t *testing.T) {
	p := runConfigInCwd2709(t)
	afterInitConfig(t, func() { swapConfig(t, p) })
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test\n"), 0o600))

	out, err := runRoot(t, "upload", src, "s3://b/p", "--quiet")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "sets security.require_encryption, so upload needs a KMS key")
	assert.NotErrorIs(t, err, config.ErrUnreadableConfig)

	cf, _, err := config.LoadConfigFile(cfgFile)
	require.NoError(t, err)
	require.NotNil(t, cf)
	assert.Equal(t, floored(swappedConfig2709), string(cf.Data), "the run's pin outlived it")
}
