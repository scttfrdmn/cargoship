//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSync_BuildsOnAChainPrunedAfterAKeyChange confirms, for sync's check of
// the chain it builds on (#1629), a finding of the #1634 review: a dataset
// synced under one KMS key and then another, then pruned to its last version,
// has a HEAD that names the pruned version's objects, stored under the old
// key in a root whose manifest prune deleted. Reads accept it (#1618), and
// sync builds on it: the version it writes restores every file. The prune
// vouches for the new key, which the chain's base doesn't show (#2752).
func TestSync_BuildsOnAChainPrunedAfterAKeyChange(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k1, k2 := e.newKey(t), e.newKey(t)
	want := map[string]string{
		"a.txt": "cargoship-test 1634 a\n",
		"b.txt": "cargoship-test 1634 b\n",
		"c.txt": "cargoship-test 1634 c\n",
		"d.txt": "cargoship-test 1634 d\n",
	}
	src := writeSourceTree(t, map[string]string{"a.txt": want["a.txt"], "b.txt": want["b.txt"]})
	const prefix = "pruned1634"
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1))
	touchFile(t, src, "c.txt", want["c.txt"], time.Now().Add(-2*time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	e.pruneKeepLast(t, prefix, vs[1].DatasetID, "1", "--kms-key-id", k2)
	require.Len(t, versionsUnder(t, e, prefix), 1, "prune keeps the last version")

	touchFile(t, src, "d.txt", want["d.txt"], time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2), "sync builds on the pruned chain")
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	head := vs[1]
	require.Equal(t, vs[0].UploadID, head.PreviousManifestID)

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+head.UploadID, dest, "--all",
		"--region", testRegion)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "not trusted")
	for name, body := range want {
		got, err := os.ReadFile(filepath.Join(dest, name))
		require.NoError(t, err, out)
		assert.Equal(t, body, string(got))
	}
}

// TestSync_RefusesToDropTheKMSKeyOfTheVersionBefore is the ground on which
// the #1634 review's finding of a chain whose --kms-key-id was dropped is
// dismissed: sync never writes one. A sync without the key over a version
// whose data is under one fails (#990) and writes nothing, and --force starts
// a new full version, with no parent, which the guard has no chain to judge.
func TestSync_RefusesToDropTheKMSKeyOfTheVersionBefore(t *testing.T) {
	e := newUploadEmulator(t)
	k := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1634 drop a\n"})
	const prefix = "drop1634"
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k))
	touchFile(t, src, "b.txt", "cargoship-test 1634 drop b\n", time.Now().Add(-time.Hour))

	err := e.sync(t, src, prefix)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUsage)
	assert.ErrorContains(t, err, "--kms-key-id")
	require.Len(t, versionsUnder(t, e, prefix), 1, "nothing is written")

	require.NoError(t, e.sync(t, src, prefix, "--force"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	assert.Empty(t, vs[1].PreviousManifestID, "--force starts a new full version")
}

// TestRunOneSync_RefusesAPlantedHeadThatRecordsNoKey pins a finding of the
// #1634 review for ghostship (#1629): a write-only writer can't see its data,
// so it judges each plaintext manifest by the key the manifest records its
// data under. A plaintext HEAD planted over its chain, naming no data and
// recording no key, was accepted, and the cycle built on it. It is judged by
// the key the version below records, whose data it decides.
func TestRunOneSync_RefusesAPlantedHeadThatRecordsNoKey(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	k := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1634 a\n", "b.txt": "cargoship-test 1634 b\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")))
	p.enc = syncEncryption{kmsKeyID: k, kmsClient: e.kms}

	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "c.txt", "cargoship-test 1634 c\n", time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Len(t, versionsUnder(t, e, p.prefix), 2)

	v1 := deletionTestVersions(t, e, p.prefix)[0]
	e.plantEmptyHead(t, p.prefix, res.Result.UploadID, emptyHead{deleted: []string{pathOf(t, v1, "b.txt")}})
	planted, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, res.Result.UploadID)
	require.NoError(t, err)
	require.Nil(t, planted.Encryption, "the planted HEAD records no key")

	touchFile(t, src, "d.txt", "cargoship-test 1634 d\n", time.Now().Add(-time.Hour))
	_, err = runOneSync(ctx, p)
	t.Log(err)
	require.Error(t, err, "the cycle must not build on the planted HEAD")
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	assert.Len(t, versionsUnder(t, e, p.prefix), 2, "no version is built on it")
}
