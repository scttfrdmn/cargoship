//go:build integration

package cmd

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSecurityPolicyKeys_WritersRefuseAndReadersRun pins #2318 on the
// emulator. With security.blocked_extensions in the config file, which
// nothing enforces, upload stored the .exe it named and exited 0. It now
// refuses, exit 2, and stores nothing, with --ignore-budget too; list, verify
// and restore of an upload stored before still run, since the key concerns
// writes.
func TestSecurityPolicyKeys_WritersRefuseAndReadersRun(t *testing.T) {
	path := unparseableConfigHome(t, "")
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test policy 2318\n", "b/c.exe": "cargoship-test 2318\n"})
	stored := fmt.Sprintf("policy-2318-%d", time.Now().UnixNano())
	id := e.uploadedIDWith(t, src, stored)
	require.NoError(t, os.WriteFile(path, []byte("security:\n  blocked_extensions: [.exe]\n"), 0o600))

	for _, ignore := range []bool{false, true} {
		prefix := fmt.Sprintf("policy-2318-w-%d", time.Now().UnixNano())
		args := []string{"upload", src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"}
		if ignore {
			args = append(args, "--ignore-budget")
		}
		out, err := runRootAll(t, args...)
		require.Error(t, err, "upload must refuse a policy it doesn't enforce (%v): %s", args, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "security.blocked_extensions")
		assert.Contains(t, err.Error(), "CargoShip doesn't enforce it")
		assert.Empty(t, e.keys(t, prefix), "nothing may be stored")
	}

	url := "s3://" + e.bucket + "/" + stored + "/uploads/" + id
	for _, args := range [][]string{
		{"list", url, "--region", testRegion},
		{"verify", url, "--region", testRegion},
		{"restore", url, t.TempDir(), "--all", "--region", testRegion},
	} {
		out, err := runRootAll(t, args...)
		require.NoError(t, err, "%v writes nothing, so it isn't refused: %s", args, out)
	}
}

// TestOldSetupDefaultStorageClasses_UploadRuns pins the #2318 review on the
// emulator: with a config file as an older setup saved it, whose
// security.allowed_storage_classes is the six-class default (here in an
// order of its own), upload stores its upload and exits 0, as it did before
// #2318. With one class less it is refused, exit 2, and stores nothing.
func TestOldSetupDefaultStorageClasses_UploadRuns(t *testing.T) {
	path := unparseableConfigHome(t, "")
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test old setup 2318\n"})

	require.NoError(t, os.WriteFile(path, []byte(oldSetupFile("INTELLIGENT_TIERING", "STANDARD", "DEEP_ARCHIVE",
		"STANDARD_IA", "GLACIER", "ONEZONE_IA")), 0o600))
	prefix := fmt.Sprintf("old-setup-2318-%d", time.Now().UnixNano())
	out, err := runRootAll(t, "upload", src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--quiet")
	require.NoError(t, err, "the default an older setup wrote isn't a policy: %s", out)
	assert.NotEmpty(t, e.keys(t, prefix), "the upload is stored")

	require.NoError(t, os.WriteFile(path, []byte(oldSetupFile(oldSetupClasses[:5]...)), 0o600))
	prefix = fmt.Sprintf("old-setup-less-2318-%d", time.Now().UnixNano())
	out, err = runRootAll(t, "upload", src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--quiet")
	require.Error(t, err, "a list someone chose is refused: %s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Empty(t, e.keys(t, prefix), "nothing may be stored")
}

// TestOldSetupDefaultStorageClasses_RefreshRefusesGlacierIR pins the #2318
// review's round 3 for a running agent: with the six-class default an older
// setup wrote in its config file, a config pulled on refresh that stores in
// GLACIER_IR, which the list doesn't name, is refused, and the agent keeps
// running the config it had, which it doesn't replace in its baseline.
func TestOldSetupDefaultStorageClasses_RefreshRefusesGlacierIR(t *testing.T) {
	path := unparseableConfigHome(t, "")
	f := newFleetPull(t)
	require.NoError(t, os.WriteFile(path, []byte(oldSetupFile(oldSetupClasses...)), 0o600))
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test refresh 2318\n"})
	f.publishSignedBeforeStrictKeys(t, "w1", scanIntervalConfig(1, f.e.bucket, src, "300ms"))

	allowShortIntervals(t)
	log, stop := f.startAgent(t, "w1", "--min-interval", "100ms")
	waitFor(t, log, "backed up", func(s string) bool { return strings.Contains(s, "backup cycle complete") })
	saved := f.savedBaseline(t, "w1")

	f.publishSignedBeforeStrictKeys(t, "w1", strings.Replace(scanIntervalConfig(2, f.e.bucket, src, "300ms"),
		"s3_config:\n", "s3_config:\n  storage_class: GLACIER_IR\n", 1))
	waitFor(t, log, "refused v2", func(s string) bool {
		i := strings.Index(s, "config refresh refused; keeping last-good")
		return i >= 0 && strings.Contains(s[i:], "it stores in GLACIER_IR") && strings.Contains(s[i:], cycleLine)
	})
	stop()
	assert.NotContains(t, log.String(), "adopted new config", "v2 isn't adopted")
	assert.Equal(t, saved, f.savedBaseline(t, "w1"), "nor saved as the baseline")
}
