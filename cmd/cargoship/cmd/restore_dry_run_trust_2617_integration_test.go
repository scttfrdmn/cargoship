//go:build integration

package cmd

import (
	"encoding/json"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// dryRunJSON2617 runs `restore url dest --all --dry-run --json` with args,
// and returns its stdout, the JSON report, and its error.
func dryRunJSON2617(t *testing.T, url, dest string, args ...string) (string, error) {
	t.Helper()
	c := NewRestoreCmd()
	c.SetArgs(append([]string{url, dest, "--region", testRegion, "--all", "--dry-run", "--json"}, args...))
	c.SetOut(io.Discard)
	c.SetErr(io.Discard)
	c.SilenceUsage = true
	var err error
	stdout := captureStdout(t, func() { err = c.Execute() })
	return stdout, err
}

// requireReadRefused checks that err and stdout, of a --json dry run of a
// restore some of whose reads the guard refuses, are the plan, with the
// refusal as read_refused, and exit 1, as the restore would (#2617).
func requireReadRefused(t *testing.T, err error, stdout string) {
	t.Helper()
	require.Error(t, err, stdout)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	var got struct {
		ReadRefused string `json:"read_refused"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), stdout)
	assert.Contains(t, got.ReadRefused, "restore refused: ")
}

// assertDryRunsRefuse checks that a dry run of restore, with and without
// --json, and of download, of upload url exits 1 with the refusal the real
// command gives, which wraps ErrManifestDowngrade (#2617), and writes
// nothing. A dry run exited 0 with a full plan for such a version: the
// guard the real command reads through was never asked.
func assertDryRunsRefuse(t *testing.T, url string) {
	t.Helper()
	t.Run("restore --dry-run", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--dry-run", "--region", testRegion)
		t.Log(out)
		require.Error(t, err, "restore --dry-run must refuse what restore refuses:\n%s", out)
		assert.Equal(t, ExitError, ExitCode(err))
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assert.ErrorContains(t, err, "restore refused: ")
		assertNoFiles(t, dest)
	})
	t.Run("restore --dry-run --json", func(t *testing.T) {
		dest := t.TempDir()
		stdout, err := dryRunJSON2617(t, url, dest)
		require.Error(t, err, stdout)
		assert.Equal(t, ExitError, ExitCode(err))
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		var got struct {
			DryRun      bool   `json:"dry_run"`
			ReadRefused string `json:"read_refused"`
		}
		require.NoError(t, json.Unmarshal([]byte(stdout), &got), "the plan is still reported: %s", stdout)
		assert.True(t, got.DryRun)
		assert.Contains(t, got.ReadRefused, "restore refused: ", "and says why it exits 1")
		assertNoFiles(t, dest)
	})
	t.Run("download --dry-run", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewDownloadCmd(), url, dest, "--dry-run", "--region", testRegion)
		t.Log(out)
		require.Error(t, err, "download --dry-run must refuse what download refuses:\n%s", out)
		assert.Equal(t, ExitError, ExitCode(err))
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assert.ErrorContains(t, err, "download refused: ")
		assertNoFiles(t, dest)
	})
}

// TestDryRun_RefusesAVersionTheCommandRefuses pins #2617 with its repro: a
// chain whose v1 is sealed under KMS key K1 and v2 under K2, which isn't
// trusted. restore and download exit 1 with "restore refused: … sealed under
// KMS key …", and their --dry-run exited 0 with a full plan, saying nothing.
// Trusting both keys, as the real command needs for a change of key, lets
// the dry run through, as it lets the restore.
func TestDryRun_RefusesAVersionTheCommandRefuses(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k1, k2 := e.newKey(t), e.newKey(t)
	const prefix = "dryrun2617"
	_, v2 := encryptedDataset2300(t, e, prefix, k1)
	e.sealUnder(t, v2, k2)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2.UploadID

	t.Run("the restore refuses it", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
		require.Error(t, err, out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assertNoFiles(t, dest)
	})
	assertDryRunsRefuse(t, url)
	t.Run("the dry run names the key and the way past", func(t *testing.T) {
		out, err := runOut(t, NewRestoreCmd(), url, t.TempDir(), "--all", "--dry-run", "--region", testRegion)
		require.Error(t, err, out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.ErrorContains(t, err, k2)
		assert.ErrorContains(t, err, "--trust-manifest-key")
	})
	t.Run("trusted on request", func(t *testing.T) {
		trust := []string{"--trust-manifest-key", k1, "--trust-manifest-key", k2}
		stdout, err := dryRunJSON2617(t, url, t.TempDir(), trust...)
		require.NoError(t, err, stdout)
		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(stdout), &got), stdout)
		assert.NotContains(t, got, "read_refused")
		out, err := runOut(t, NewDownloadCmd(), append([]string{url, t.TempDir(), "--dry-run", "--region", testRegion}, trust...)...)
		require.NoError(t, err, out)
		out, err = runOut(t, NewRestoreCmd(), append([]string{url, t.TempDir(), "--all", "--region", testRegion}, trust...)...)
		require.NoError(t, err, "the restore reads it then too:\n%s", out)
	})
}
