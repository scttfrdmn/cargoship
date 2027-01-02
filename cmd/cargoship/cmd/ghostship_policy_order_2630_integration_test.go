//go:build integration

package cmd

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// policyFile2630 is a config file that sets a security policy nothing
// enforces, which every writer refused (#2318), and every command refuses
// since #3171, as a key nothing reads.
const policyFile2630 = "security:\n  blocked_extensions: [.exe]\n"

// runOnceFromRoot is runOnce through the root command, as main runs it, so
// the config file is checked as every run checks it (initConfig).
func (f *fleetPull) runOnceFromRoot(t *testing.T, writerID string) (string, error) {
	t.Helper()
	return runRootAll(t, "ghostship", "run", "--config-url", "s3://"+f.e.bucket+"/"+f.base, "--public-key", f.pub,
		"--writer-id", writerID, "--once", "--ignore-budget", "--region", testRegion,
		"--manifest-cache-dir", t.TempDir(), "--config-baseline-dir", f.baselineDir)
}

// TestGhostshipRun_AnUnenforcedPolicyRefusesBeforeAConfigIsAdopted pins #2630
// area E's ordering item. With --config-url, a config file that sets a
// security policy nothing enforces refused the run, exit 2, only after the
// pulled config was adopted and saved as the writer's baseline: v2 became the
// baseline of a run that never ran, and a first start saved one. It refuses
// before the pull now, and the baseline is left as it was: since #3171 at
// the start of the run, as every command refuses a key nothing reads.
func TestGhostshipRun_AnUnenforcedPolicyRefusesBeforeAConfigIsAdopted(t *testing.T) {
	t.Run("a writer with a baseline", func(t *testing.T) {
		path := unparseableConfigHome(t, "")
		f := newFleetPull(t)
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test order 2630\n"})
		f.publish(t, "w1", "w1", f.config("w1", 1, "", src))
		out, err := f.runOnce(t, "w1")
		require.NoError(t, err, "run 1, on v1: %s", out)
		saved := f.savedBaseline(t, "w1")

		require.NoError(t, os.WriteFile(path, []byte(floored(policyFile2630)), 0o600))
		f.publish(t, "w1", "w1", f.config("w1", 2, "", src))
		out, err = f.runOnceFromRoot(t, "w1")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "security.blocked_extensions (line 2)")
		assert.Equal(t, string(saved), string(f.savedBaseline(t, "w1")), "v2 is saved as the baseline of a run that didn't run")
	})

	t.Run("a first start", func(t *testing.T) {
		path := unparseableConfigHome(t, "")
		f := newFleetPull(t)
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test order 2630\n"})
		require.NoError(t, os.WriteFile(path, []byte(floored(policyFile2630)), 0o600))
		f.publish(t, "w1", "w1", f.config("w1", 1, "", src))
		out, err := f.runOnceFromRoot(t, "w1")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "security.blocked_extensions (line 2)")
		assert.NoFileExists(t, f.baselineFile(t, "w1"), "v1 is saved as the baseline of a run that didn't run")
	})
}
