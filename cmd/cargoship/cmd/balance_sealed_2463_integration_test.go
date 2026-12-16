//go:build integration

package cmd

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_RefusesAManifestReadSealedThatSaysItIsnt pins #2463. Balance
// judged an upload's encryption by what its manifest's content records, not
// by how it was read: a manifest read from its encrypted object whose
// content records no encryption, which only someone other than CargoShip
// seals, was planned by --dry-run, and --execute wrote its new chunks before
// the manifest's write failed. --execute, --dry-run and --repair refuse it,
// with the writers' refusal (ErrManifestDowngrade), before anything is
// written. The analysis, which writes nothing, still reports.
func TestBalance_RefusesAManifestReadSealedThatSaysItIsnt(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-sealed-2463"
	files := map[string]string{}
	for i := range 4 {
		files[fmt.Sprintf("f%03d.dat", i)] = fmt.Sprintf("cargoship-test 2463 %d %0*d\n", i, 8*1024, i)
	}
	src := writeSourceTree(t, files)
	key := e.newKey(t)
	out, err := e.upload(t, src, prefix, "--direct-upload=false", "--shard-count", "4", "--kms-key-id", key,
		"--encrypt-manifest")
	require.NoError(t, err, out)
	ids := uploadIDs1937(t, e, prefix)
	require.Len(t, ids, 1)
	id := ids[0]
	// Nothing in its content says it is encrypted, so the rebalance's own
	// refusal of an encrypted upload doesn't apply.
	e.resealWith(t, prefix, id, key, func(m *manifest.Manifest) { m.Encryption = nil })
	before := objectsUnder2090(t, e.s3, e.bucket, prefix)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

	for _, args := range [][]string{{"--dry-run"}, {"--execute", "--yes"}, {"--repair"}, {"--repair", "--execute"}} {
		out, err := runOut(t, NewBalanceCmd(), slices.Concat([]string{url, "--region", testRegion}, args)...)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade, "%v", args)
		assert.Equal(t, ExitError, ExitCode(err), "%v", args)
		// The review of #2466: said of the one upload balance reads, not of
		// an upload "of the chain of" it.
		// The review of #2466 again: in the writers' words
		// (unclaimedSealText), so the two can't drift apart.
		assert.ErrorContains(t, err, "refusing to balance "+id+", so nothing was changed: refusing a possible downgrade "+
			"to a plaintext manifest: upload "+id+", the one this balance reads, was read from its encrypted manifest s3://"+
			e.bucket+"/", "%v", args)
		assert.ErrorContains(t, err, ", but what it holds records no manifest encryption. CargoShip seals only a "+
			"manifest that records it, so this one wasn't written by CargoShip, and what it records of the dataset's "+
			"encryption isn't trusted", "%v", args)
		assert.NotContains(t, err.Error(), "of the chain of", "%v", args)
		assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "%v: nothing written or deleted", args)
	}

	out, err = runOut(t, NewBalanceCmd(), url, "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Shard Balance Analysis")
}
