//go:build integration

package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// sealUnclaimed2452 stores again the encrypted manifest of upload id under
// prefix, sealed under key as before, with content that records no manifest
// encryption: a seal CargoShip never writes (#163), as someone who may write
// to the bucket and use the key can. It returns the manifest it stored.
func (e *uploadEmulator) sealUnclaimed2452(t *testing.T, prefix, id, key string) *manifest.Manifest {
	t.Helper()
	return e.resealWith(t, prefix, id, key, func(m *manifest.Manifest) { m.Encryption.ManifestEncrypted = false })
}

// resealWith is sealUnclaimed2452 with the content changed by mutate, which
// must leave it recording no manifest encryption (#2463).
func (e *uploadEmulator) resealWith(t *testing.T, prefix, id, key string, mutate func(*manifest.Manifest)) *manifest.Manifest {
	t.Helper()
	ctx := context.Background()
	m, src, err := manifest.DownloadFromS3WithOptions(ctx, e.s3, e.kms, e.bucket, prefix, id, manifest.DownloadOptions{})
	require.NoError(t, err)
	require.True(t, src.Encrypted, "upload %s has an encrypted manifest", id)
	require.True(t, m.Encryption != nil && m.Encryption.ManifestEncrypted, "and its content records it")
	mutate(m)
	plain, err := m.ToJSON()
	require.NoError(t, err)
	sealed, err := encryption.NewKMSEncryptor(e.kms, key).EncryptManifest(ctx, plain, encryption.ManifestIdentity{UploadID: id})
	require.NoError(t, err)
	body, err := json.Marshal(sealed)
	require.NoError(t, err)
	if strings.HasSuffix(src.Key, ".gz") {
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		_, err = zw.Write(body)
		require.NoError(t, err)
		require.NoError(t, zw.Close())
		body = b.Bytes()
	}
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(src.Key), Body: bytes.NewReader(body)})
	require.NoError(t, err)

	again, src, err := manifest.DownloadFromS3WithOptions(ctx, e.s3, e.kms, e.bucket, prefix, id, manifest.DownloadOptions{})
	require.NoError(t, err)
	require.True(t, src.Encrypted, "it is read from its encrypted manifest object")
	require.False(t, again.Encryption != nil && again.Encryption.ManifestEncrypted, "whose content says it isn't encrypted")
	return again
}

// TestPrune_RefusesAVersionReadSealedThatSaysItIsnt pins #2452. Prune
// refused an encrypted-manifest dataset (#1937) by the flag in each
// version's content, not by what its read saw: a version read from an
// encrypted manifest object whose content records no manifest encryption,
// which only someone other than CargoShip seals, was planned and compacted
// as a plaintext one, and `dataset versions`, which the refusal points to,
// marked it plain. Both go by the read too: prune refuses, in a dry run too,
// changing nothing, and the listing marks the version encrypted.
//
// #2463: prune refuses such a version with the writers' tampering message,
// not as a genuine encrypted-manifest dataset, whose remedy, the
// troubleshooting row's, ends by deleting the versions: someone may write
// to the bucket and use the key, so the user finds out who first.
func TestPrune_RefusesAVersionReadSealedThatSaysItIsnt(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-sealed-2452"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2452 a\n"})
	// Chunked, as an --encrypt-manifest version is (#1037): prune refuses a
	// chain that mixes the two before it plans.
	out, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.NoError(t, err, out)
	ids := uploadIDs1937(t, e, prefix)
	require.Len(t, ids, 1)
	v1 := ids[0]
	key := e.newKey(t)
	require.NoError(t, os.WriteFile(filepath.Join(src, "b.txt"), []byte("cargoship-test 2452 b\n"), 0o600))
	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1),
		"--kms-key-id", key, "--encrypt-manifest")
	require.NoError(t, err, out)
	ids = uploadIDs1937(t, e, prefix)
	require.Len(t, ids, 2)
	v2 := ids[slices.IndexFunc(ids, func(id string) bool { return id != v1 })]
	require.Equal(t, v1, e.sealUnclaimed2452(t, prefix, v2, key).PreviousManifestID, "v2 builds on v1")
	before := objectsUnder2090(t, e.s3, e.bucket, prefix)
	url := "s3://" + e.bucket + "/" + prefix

	for _, dry := range []bool{true, false} {
		args := []string{"prune", url, "--dataset-id", v1, "--keep-last", "1", "--force", "--region", testRegion}
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := runOut(t, NewDatasetCmd(), args...)
		require.Error(t, err, "dry run %v:\n%s", dry, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade, "dry run %v", dry)
		assert.ErrorContains(t, err, "refusing to prune dataset "+v1+", so nothing was changed: "+
			manifest.ErrManifestDowngrade.Error()+": version "+v2+" was read from its encrypted manifest s3://"+e.bucket+"/")
		assert.ErrorContains(t, err, "CargoShip seals only a manifest that records it, so this one wasn't written by "+
			"CargoShip, and what it records of the dataset's encryption isn't trusted. Find out who wrote it before you "+
			"prune, balance or restore the dataset")
		assert.NotContains(t, err.Error(), "prune does not yet support encrypted-manifest datasets",
			"the forged version isn't refused as a genuine encrypted one")
		assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "dry run %v: nothing written or deleted", dry)
	}

	stdout, stderr, err := runStreams1854(t, NewDatasetCmd(), "versions", url, "--dataset-id", v1, "--json", "--region", testRegion)
	require.NoError(t, err, stdout+stderr)
	byID := versionsJSON1937(t, stdout)
	require.Len(t, byID, 2, stdout)
	assert.Equal(t, true, byID[v2]["manifest_encrypted"], "the listing the refusal names marks v2 encrypted")
	assert.Equal(t, false, byID[v1]["manifest_encrypted"])
}
