//go:build integration

package cmd

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_RefusesAMisbalancedVersionUntilRepaired pins #2450. A balance
// of a release from v0.31.0 to v0.51.1 stored another version's bytes as
// f000.dat (#1930), which verify --deep reports MISBALANCED and balance
// --repair points back at its original chunk. Only --repair checked the
// version: a plain balance --execute moved it, and the files beside it, and
// deleted the chunks it vacated, which can be the chunk that holds the
// file's own bytes, the one its repair reads, as prune and delete, which
// refuse such a version since #2432, would. Balance --execute refuses it
// too, before it writes anything, and --dry-run says it would; neither
// changes anything, and --accept-unresolved, which accepts no failing file,
// doesn't change that. Once balance --repair --execute has repaired it, and
// marked it checked, the balance goes on, and restores byte-identical.
func TestBalance_RefusesAMisbalancedVersionUntilRepaired(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-misbalanced-2450"
	want, kept, _ := misbalancedVersion(t, e, prefix, false, func() (map[string]string, []string, string) {
		return compactionRaceChain(t, e, prefix, 2, "--no-file-checksums")
	})
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept
	before := objectsUnder2090(t, e.s3, e.bucket, prefix)

	for _, args := range [][]string{{"--dry-run"}, {"--execute", "--yes"}, {"--execute", "--yes", "--accept-unresolved"}} {
		out, err := runOut(t, NewBalanceCmd(), append([]string{url, "--region", testRegion}, args...)...)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.Contains(t, out, "f000.dat MISBALANCED: its bytes differ from those of its original chunk", "%v", args)
		assert.Contains(t, out+err.Error(), "refusing to balance: version "+kept+" holds 1 file(s) that a balance "+
			"of a release from v0.31.0 to v0.51.1 moved and verify --deep fails", "%v", args)
		assert.Contains(t, out+err.Error(), "`cargoship balance "+url+" --repair`, then the same with --execute", "%v", args)
		assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "%v: nothing written or deleted", args)
		if args[0] == "--dry-run" {
			assert.Contains(t, out, "Dry Run Results", "the dry run shows its plan")
			assert.Contains(t, out, "⛔ This balance --execute would be REFUSED: refusing to balance")
		}
	}

	// An upload --threshold calls balanced isn't checked: nothing is moved,
	// and nothing deleted.
	for _, args := range [][]string{{"--dry-run"}, {"--execute", "--yes"}} {
		out, err := runOut(t, NewBalanceCmd(), append([]string{url, "--threshold", "10", "--region", testRegion}, args...)...)
		require.NoError(t, err, "%v:\n%s", args, out)
		assert.Contains(t, out, "No rebalancing needed", "%v", args)
		assert.NotContains(t, out, "MISBALANCED", "%v", args)
	}

	out, err := runOut(t, NewBalanceCmd(), url, "--repair", "--execute", "--region", testRegion)
	require.NoError(t, err, out)
	require.Contains(t, out, "f000.dat REPAIRED")

	out, err = runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--region", testRegion)
	require.NoError(t, err, "a version marked checked isn't checked again:\n%s", out)
	assert.NotContains(t, out, "refusing to balance")
	assert.Contains(t, out, "Files moved:")
	restoresAll(t, url, want)
}

// TestBalance_AnOrderUnknownFileNeedsAcceptUnresolved: with the compaction's
// backup gone and f000.dat's original chunk vacated and deleted, when a
// balance before v0.52.0 moved it can't be told and nothing vouches for it
// (ORDER UNKNOWN), which verify --deep only warns of. Balance --execute
// refuses it until --accept-unresolved, as prune and delete do (#2432), and
// with it moves the files, f000.dat with no origin recorded, so verify
// --deep still reports it.
func TestBalance_AnOrderUnknownFileNeedsAcceptUnresolved(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-unknown-2450"
	_, kept, _ := misbalancedVersion(t, e, prefix, true, func() (map[string]string, []string, string) {
		return compactionRaceChain(t, e, prefix, 2, "--no-file-checksums")
	})
	_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ) + manifest.CompactionBackupSuffix)})
	require.NoError(t, err)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept
	before := objectsUnder2090(t, e.s3, e.bucket, prefix)

	out, err := runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--region", testRegion)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, out, "f000.dat ORDER UNKNOWN")
	assert.ErrorContains(t, err, "refusing to balance: version "+kept+" holds 1 file(s) that such a balance moved, "+
		"whose balance can't be ordered against its version's compaction")
	assert.ErrorContains(t, err, "run the balance again with --accept-unresolved")
	assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "nothing written or deleted")

	// The review of #2466: a dry run shows its plan and says the run would
	// be refused, exit 1; with --accept-unresolved it warns, as the run
	// would, and exits 0. Neither writes anything.
	out, err = runOut(t, NewBalanceCmd(), url, "--dry-run", "--region", testRegion)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, out, "f000.dat ORDER UNKNOWN")
	assert.Contains(t, out, "Dry Run Results", "the dry run shows its plan")
	assert.Contains(t, out, "⛔ This balance --execute would be REFUSED: refusing to balance: version "+kept+
		" holds 1 file(s) that such a balance moved")
	out, err = runOut(t, NewBalanceCmd(), url, "--dry-run", "--accept-unresolved", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "--accept-unresolved accepts the 1 file(s) of version "+kept+" whose order can't be told")
	assert.Contains(t, out, "Dry Run Results")
	assert.NotContains(t, out, "would be REFUSED")
	assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "a dry run writes and deletes nothing")

	out, err = runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--accept-unresolved", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "--accept-unresolved accepts the 1 file(s) of version "+kept+" whose order can't be told")
	assert.Contains(t, out, "Files moved:")
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Regexp(t, `order unknown: 1 moved files: [^\n]*f000\.dat`, out, "an accepted file isn't cleared by the balance")
}
