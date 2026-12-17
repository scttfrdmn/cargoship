//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSync_EncryptsADatasetRotatedByADeletionOnlySync pins #2501. A dataset
// synced under K1, then by a sync under K2 that only deleted a file, reads as
// one rotated to K2 (#2194): that version names no data, records K2, and its
// manifest is stored under K2. A sync under K2 with --encrypt-manifest over
// it was refused: the walk below the version it would seal passed over the
// deletion-only version, as it names no data, and charged the rotation to it,
// so the writer wanted K1 trusted, and every read of a version sealed so
// refused it. The deletion-only version's manifest under K2 is now that
// walk's evidence. A sync under K3 over it is still refused, naming K1.
func TestSync_EncryptsADatasetRotatedByADeletionOnlySync(t *testing.T) {
	e := newUploadEmulator(t)
	k1, k2, k3 := e.newKey(t), e.newKey(t), e.newKey(t)
	const prefix = "rotated-deletion-2501"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2501 a\n", "b.txt": "cargoship-test 2501 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1))
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--track-deletes"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	require.Empty(t, vs[1].Files, "a deletion-only version")
	touchFile(t, src, "c.txt", "cargoship-test 2501 c\n", time.Now().Add(-time.Hour))

	err := e.sync(t, src, prefix, "--kms-key-id", k3, "--encrypt-manifest", "--track-deletes")
	require.Error(t, err, "K3 is no key of this dataset")
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), k1)
	require.Empty(t, encryptedVersions(t, e, prefix))

	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--encrypt-manifest", "--track-deletes"),
		"the dataset's key since the deletion-only sync")
	ev := encryptedVersions(t, e, prefix)
	require.Len(t, ev, 1)
	require.Equal(t, vs[1].UploadID, ev[0].PreviousManifestID)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + ev[0].UploadID
	out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "not trusted")
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
	assert.Equal(t, map[string]string{"a.txt": "cargoship-test 2501 a\n", "c.txt": "cargoship-test 2501 c\n"},
		restoredTree(t, e, prefix, ev[0].UploadID))
}
