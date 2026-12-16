//go:build integration

package cmd

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestReaders_APlaintextVersionOverOneResealedUnderAnotherKey pins #2421's
// review 2, item 5, on the emulator. Two plaintext syncs under K, then v1's
// manifest replaced by an encrypted one sealed under OTHER, without b.txt,
// its data left under K. A read judges v2, stored under K, against v1's
// envelope key, and refuses the change of key. The commands that read the
// manifests but no data (dvc export, list, info, the dataset commands)
// judged only links between encrypted versions, so they took it with no
// warning. They now HEAD each plaintext manifest over an encrypted one and
// judge it as a read does.
func TestReaders_APlaintextVersionOverOneResealedUnderAnotherKey(t *testing.T) {
	e := newUploadEmulator(t)
	key, other := e.newKey(t), e.newKey(t)
	const prefix = "plainover2415"
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 2415 plain a\n",
		"b.txt": "cargoship-test 2415 plain b\n",
	})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
	touchFile(t, src, "c.txt", "cargoship-test 2415 plain c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
	vs := e.versionsUnder(t, prefix, 2)
	v1, v2 := vs[0], vs[1]
	require.Equal(t, v1.UploadID, v2.PreviousManifestID)

	forged := *v1
	forged.Files, forged.TotalBytes = nil, 0
	for _, f := range v1.Files {
		if filepath.Base(f.Path) != "b.txt" {
			forged.Files = append(forged.Files, f)
			forged.TotalBytes += f.Size
		}
	}
	require.Len(t, forged.Files, len(v1.Files)-1)
	forged.TotalFiles = int64(len(forged.Files))
	_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, v1.UploadID, manifest.ManifestFileNameGZ))})
	require.NoError(t, err)
	e.sealUnder(t, &forged, other)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2.UploadID

	t.Run("restore", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
		require.Error(t, err, out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assertNoFiles(t, dest)
	})
	assertMetadataReadersJudgeKeys(t, e, prefix, url, v1.UploadID, other)
	t.Run("the refusal names both keys and both versions", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "dvc")
		_, err := runOut(t, NewDVCCmd(), "export", url, dir, "--region", testRegion)
		require.Error(t, err)
		for _, s := range []string{"upload " + v1.UploadID, "upload " + v2.UploadID + ", which builds on it",
			"--trust-manifest-key " + other, "--trust-manifest-key " + key} {
			assert.Contains(t, err.Error(), s)
		}
	})
	t.Run("both keys trusted", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "dvc")
		out, err := runOut(t, NewDVCCmd(), "export", url, dir, "--trust-manifest-key", key+","+other, "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "trusted on request (--trust-manifest-key ")
	})
}
