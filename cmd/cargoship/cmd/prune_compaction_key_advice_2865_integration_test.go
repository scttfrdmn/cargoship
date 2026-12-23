//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_TheWayOutOfACompactionOverAKeyChangeTrustsTheFullVersionsKey
// pins #2865, 1: prune refuses to compact a version over a change of key it
// stored no data under (#2638 review), and says to write a full version of
// the dataset with sync --force and prune again. The prune after
// sync --force --kms-key-id naming a key then removes versions whose data is
// under a key the full version doesn't show, and refuses that too, unless
// --trust-manifest-key names the full version's key (#2657). The advice
// didn't say so. It does now, and the way out it names works.
func TestPrune_TheWayOutOfACompactionOverAKeyChangeTrustsTheFullVersionsKey(t *testing.T) {
	e := newUploadEmulator(t)
	k1, k2 := e.newKey(t), e.newKey(t)
	const prefix = "compaction-keys-2865"
	src, dataset := e.rotatedDataset2638(t, prefix, k1, k2)
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--track-deletes"))

	out, err := e.prune2614(t, prefix, dataset)
	require.ErrorIs(t, err, manifest.ErrCompactionKeys, out)
	assert.ErrorContains(t, err, "write a full version of the dataset (sync --force)")
	assert.ErrorContains(t, err, "prune again with --trust-manifest-key naming that key's ARN or ID")

	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--force", "--track-deletes"))
	out, err = e.prune2614(t, prefix, dataset)
	require.Error(t, err, "the prune the advice names, without the flag:\n%s", out)
	assert.ErrorContains(t, err, "--trust-manifest-key")
	out, err = e.prune2614(t, prefix, dataset, "--trust-manifest-key", k2)
	require.NoError(t, err, out)

	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1, "the full version alone is kept")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[0].UploadID
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
}
