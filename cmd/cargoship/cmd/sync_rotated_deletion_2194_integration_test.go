//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSync_ADeletionOnlyVersionAfterAKeyRotationIsTrusted pins #2194. A
// `sync --kms-key-id K2 --track-deletes` whose only change is a deletion,
// after syncs under K1, writes a version with no data of its own, its
// plaintext manifest stored under K2, the key it records. The plaintext-
// manifest guard (#1615) judged it against v1's data, under K1, and refused
// it: restore, verify --deep and every later sync refused the dataset, and
// only --trust-plaintext-manifest got past. A version that names no data is
// judged as stored, as a writer that can't see the data judges one
// (judgeClaim): its manifest is stored under a KMS key, which it records.
func TestSync_ADeletionOnlyVersionAfterAKeyRotationIsTrusted(t *testing.T) {
	e := newUploadEmulator(t)
	k1, k2 := e.newKey(t), e.newKey(t)
	const prefix = "rotated-deletion-2194"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2194 a\n", "b.txt": "cargoship-test 2194 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1))
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--track-deletes"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	head := vs[1]
	require.Empty(t, head.Files, "a deletion-only version")
	require.Len(t, head.DeletedPaths, 1)
	require.NotNil(t, head.Encryption)
	require.Equal(t, k2, head.Encryption.DataKMSKeyID, "it records the key it is stored under")

	assert.Equal(t, map[string]string{"a.txt": "cargoship-test 2194 a\n"}, restoredTree(t, e, prefix, head.UploadID))
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + head.UploadID
	out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
	assert.NotContains(t, out, "not trusted")
	out, err = runOut(t, NewVerifyCmd(), url, "--region", testRegion)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "verify --deep refuses this manifest")

	// The next sync builds on it, as do the ones after.
	out, err = runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--kms-key-id", k2, "--track-deletes",
		"--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "No changes detected")
	touchFile(t, src, "c.txt", "cargoship-test 2194 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--track-deletes"))
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	assert.Equal(t, head.UploadID, vs[2].PreviousManifestID)
	assert.Equal(t, map[string]string{"a.txt": "cargoship-test 2194 a\n", "c.txt": "cargoship-test 2194 c\n"},
		restoredTree(t, e, prefix, vs[2].UploadID))
}
