//go:build integration

package cmd

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_TrustsAChangeOfKeyItIsToldTo pins the review's second point:
// the guard balance judges by was given --trust-plaintext-manifest alone, so
// a change of key, which every reader refuses until --trust-manifest-key
// names both keys, was refused with advice to pass that flag, which balance
// didn't take: "unknown flag". Here a plaintext version under k1 builds on
// one whose data is under k1 and whose envelope is sealed under k2, a change
// of key from the envelope's (#2415). Balance takes the flag now, as readers
// and sync do, and refuses it without --repair, --execute or --dry-run,
// which judge the chain, exit 2.
func TestBalance_TrustsAChangeOfKeyItIsToldTo(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "rekeyed2614"
	k1, k2 := e.newKey(t), e.newKey(t)
	store := func(name, key string, args ...string) string {
		t.Helper()
		known := uploadIDs(e.keys(t, prefix), prefix)
		src := writeSourceTree(t, map[string]string{name: "cargoship-test 2614 rekeyed " + name + "\n"})
		out, err := e.upload(t, src, prefix, append([]string{"--direct-upload=false", "--shard-count", "4",
			"--kms-key-id", key}, args...)...)
		require.NoError(t, err, out)
		return e.newUploadID(t, prefix, known...)
	}
	parent := store("a.txt", k1, "--encrypt-manifest")
	pm, _, err := manifest.DownloadFromS3WithOptions(ctx, e.s3, e.kms, e.bucket, prefix, parent, manifest.DownloadOptions{})
	require.NoError(t, err)
	e.sealUnder(t, pm, k2)
	child := store("b.txt", k1)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, child)
	require.NoError(t, err)
	m.PreviousManifestID, m.DatasetID, m.VersionOrdinal = parent, pm.DatasetID, pm.VersionOrdinal+1
	require.NoError(t, m.UploadToS3(ctx, e.s3, true), "stored again under k1, as its content records")
	before := objectsUnder2090(t, e.s3, e.bucket, prefix)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + child

	out, err := runOut(t, NewBalanceCmd(), url, "--region", testRegion, "--repair", "--execute")
	t.Log(out)
	require.Error(t, err, "a change of key no flag trusts:\n%s", out)
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "--trust-manifest-key")
	assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "nothing written or deleted")

	out, err = runOut(t, NewBalanceCmd(), url, "--region", testRegion, "--repair",
		"--trust-manifest-key", k1, "--trust-manifest-key", k2)
	t.Log(out)
	require.NoError(t, err, "both keys trusted:\n%s", out)
	assert.NotContains(t, out, "would be REFUSED")

	out, err = runOut(t, NewBalanceCmd(), url, "--region", testRegion, "--trust-manifest-key", k1)
	require.Error(t, err, "the analysis judges nothing:\n%s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "--trust-manifest-key goes with --repair, --execute or --dry-run")
}

// TestBalance_RefusesAParentReadSealedThatSaysItIsnt pins the review's
// fourth point: balance refused a manifest read from its encrypted object
// whose content records no manifest encryption (refuseUnclaimedSeal, #2463)
// for the upload it reads alone. A version that upload builds on read so was
// judged by the guard only, as sync doesn't judge it (#2363 review round 2):
// CargoShip seals only a manifest that records it, so someone else sealed
// that one. It is refused over the whole chain now, before the guard.
func TestBalance_RefusesAParentReadSealedThatSaysItIsnt(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "sealed-parent-2614"
	key := e.newKey(t)
	store := func(name string, args ...string) string {
		t.Helper()
		known := uploadIDs(e.keys(t, prefix), prefix)
		src := writeSourceTree(t, map[string]string{name: "cargoship-test 2614 sealed parent " + name + "\n"})
		out, err := e.upload(t, src, prefix, append([]string{"--direct-upload=false", "--shard-count", "4",
			"--kms-key-id", key}, args...)...)
		require.NoError(t, err, out)
		return e.newUploadID(t, prefix, known...)
	}
	parent := store("a.txt", "--encrypt-manifest")
	sealed := e.resealWith(t, prefix, parent, key, func(m *manifest.Manifest) { m.Encryption = nil })
	child := store("b.txt")
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, child)
	require.NoError(t, err)
	m.PreviousManifestID, m.DatasetID, m.VersionOrdinal = parent, sealed.DatasetID, sealed.VersionOrdinal+1
	require.NoError(t, m.UploadToS3(ctx, e.s3, true), "stored again under key, as its content records")
	before := objectsUnder2090(t, e.s3, e.bucket, prefix)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + child

	sealText := "upload " + parent + ", of the chain of the upload this balance reads, was read from its encrypted " +
		"manifest s3://" + e.bucket + "/"
	out, err := runOut(t, NewBalanceCmd(), url, "--region", testRegion, "--repair", "--execute")
	t.Log(out)
	require.Error(t, err, "the parent's seal records no manifest encryption:\n%s", out)
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, sealText)
	assert.ErrorContains(t, err, "records no manifest encryption")
	assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "nothing written or deleted")

	for _, args := range [][]string{{"--repair"}, {"--dry-run"}} {
		out, err := runOut(t, NewBalanceCmd(), slices.Concat([]string{url, "--region", testRegion}, args)...)
		t.Log(out)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.Contains(t, out, "would be REFUSED", "%v", args)
		assert.Contains(t, out, sealText, "%v", args)
	}
}
