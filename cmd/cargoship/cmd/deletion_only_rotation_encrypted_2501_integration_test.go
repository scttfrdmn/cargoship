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

// TestSync_EncryptsADatasetRotatedByADeletionOnlySync pins #2501, as #2515
// judges it. A dataset synced under K1, then by a sync under K2 that only
// deleted a file, reads as one rotated to K2 in a plaintext line (#2194):
// that version names no data, records K2, and its manifest is stored under
// K2. Under a version sealed under K2 that manifest is evidence of K2, as
// data under K2 is, but it doesn't end what is judged: anyone who may use K2
// can store it, over a dataset's versions under its own key, and seal a
// version over it (TestReaders_RefuseADeletionOnlyPlant). So the data under
// K1 below it is judged too, and the move is a change of key, as a move
// through a plaintext version that stored data is: a sync under K2 with
// --encrypt-manifest over it needs --trust-manifest-key K1, and each read of
// what it writes both keys trusted, until a full version under K2, which
// reads with no flag. A sync under K3 over it is refused, naming K1.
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

	err = e.sync(t, src, prefix, "--kms-key-id", k2, "--encrypt-manifest", "--track-deletes")
	require.Error(t, err, "#2515: a change of key from K1, whose data is below the deletion-only version")
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), "--trust-manifest-key "+k1)
	require.Empty(t, encryptedVersions(t, e, prefix))

	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--encrypt-manifest", "--track-deletes",
		"--trust-manifest-key", k1), "the old key trusted")
	ev := encryptedVersions(t, e, prefix)
	require.Len(t, ev, 1)
	require.Equal(t, vs[1].UploadID, ev[0].PreviousManifestID)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + ev[0].UploadID
	both := []string{"--trust-manifest-key", k1, "--trust-manifest-key", k2}

	out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, "plain verify warns:\n%s", out)
	assert.Contains(t, out, "The manifest is not trusted")
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion, "--trust-manifest-key", k2)
	t.Log(out)
	require.Error(t, err, "a change of key is trusted only when both keys are:\n%s", out)
	assert.NotContains(t, out, "Deep verification PASS")
	out, err = runOut(t, NewVerifyCmd(), append([]string{url, "--region", testRegion}, both...)...)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "not trusted")
	out, err = runOut(t, NewVerifyCmd(), append([]string{url, "--deep", "--region", testRegion}, both...)...)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), append([]string{url, dest, "--all", "--region", testRegion}, both...)...)
	require.NoError(t, err, out)
	assert.FileExists(t, filepath.Join(dest, "a.txt"))
	assert.FileExists(t, filepath.Join(dest, "c.txt"))
	assert.NoFileExists(t, filepath.Join(dest, "b.txt"))

	// A full version under K2 builds on none, and reads with no flag.
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--encrypt-manifest", "--force"))
	ev = encryptedVersions(t, e, prefix)
	require.Len(t, ev, 2)
	full := ev[len(ev)-1] // the newest: encryptedVersions sorts oldest first
	require.Empty(t, full.PreviousManifestID, "a full version")
	url = "s3://" + e.bucket + "/" + prefix + "/uploads/" + full.UploadID
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
	assert.Equal(t, map[string]string{"a.txt": "cargoship-test 2501 a\n", "c.txt": "cargoship-test 2501 c\n"},
		restoredTree(t, e, prefix, full.UploadID))
}
