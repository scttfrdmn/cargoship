//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// plantPlaintextManifest replaces version id's encrypted manifest with a
// plaintext one that claims no encryption at all and leaves out drop, as an
// attacker who can write to the bucket but can't use its KMS key would
// (#1560). The planted object is stored under the bucket's default
// encryption: without the key, it can't be stored under that key.
func (e *uploadEmulator) plantPlaintextManifest(t *testing.T, prefix, id, drop string) {
	t.Helper()
	ctx := context.Background()
	m, err := manifest.DownloadFromS3WithDecryption(ctx, e.s3, e.kms, e.bucket, prefix, id)
	require.NoError(t, err)
	m.Encryption = nil
	kept := m.Files[:0]
	for _, f := range m.Files {
		if f.Path == drop || filepath.Base(f.Path) == drop {
			m.TotalFiles--
			m.TotalBytes -= f.Size
			continue
		}
		kept = append(kept, f)
	}
	m.Files = kept
	planted, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(planted)})
	require.NoError(t, err)
	_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, manifest.EncryptedManifestFileNameGZ))})
	require.NoError(t, err)
}

// encryptedVersions returns the versions under prefix whose manifests are
// encrypted, oldest first.
func encryptedVersions(t *testing.T, e *uploadEmulator, prefix string) []*manifest.Manifest {
	t.Helper()
	var out []*manifest.Manifest
	for _, k := range e.keys(t, prefix) {
		rest, ok := strings.CutPrefix(k, prefix+"/uploads/")
		if !ok {
			continue
		}
		id, name, ok := strings.Cut(rest, "/")
		if !ok || name != manifest.EncryptedManifestFileNameGZ {
			continue
		}
		m, err := manifest.DownloadFromS3WithDecryption(context.Background(), e.s3, e.kms, e.bucket, prefix, id)
		require.NoError(t, err)
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// TestVerifyDeepAndRestore_RefuseAPlaintextManifestOverKMSData pins #1560:
// #1039 refuses a planted plaintext manifest that says it was encrypted, but
// one that claims no encryption passed `verify --deep` with a file left out,
// and restore restored what it listed. The upload's data is SSE-KMS under its
// key, and since v0.44.0 CargoShip stores every manifest of such an upload
// under that key too, so a plaintext manifest stored without it was not
// written by CargoShip. verify --deep and restore refuse it.
func TestVerifyDeepAndRestore_RefuseAPlaintextManifestOverKMSData(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 1560 a\n",
		"b.txt": "cargoship-test 1560 b\n",
	})
	const prefix = "downgrade1560"
	_, err := e.upload(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest")
	require.NoError(t, err)
	id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

	out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)

	e.plantPlaintextManifest(t, prefix, id, "b.txt")

	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	t.Log(out)
	assert.Error(t, err, "verify --deep must refuse a plaintext manifest stored without its data's KMS key:\n%s", out)
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	assert.NotContains(t, out, "Deep verification PASS")

	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	t.Log(out)
	require.Error(t, err, "restore must refuse it too:\n%s", out)
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	_, statErr := os.Stat(filepath.Join(dest, "a.txt"))
	assert.True(t, os.IsNotExist(statErr), "nothing is restored from a manifest that isn't trusted")

	// --trust-plaintext-manifest is the opt-out: it reads the manifest, and
	// says it did.
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--trust-plaintext-manifest", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "trusted on request")
	out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--trust-plaintext-manifest", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "trusted on request")
	assert.FileExists(t, filepath.Join(dest, "a.txt"))
}

// TestVerifyDeep_RefusesADowngradedAncestor pins #1560 for a sync chain: an
// older version's manifest replaced the same way changes what the newest
// version restores, though the newest one's manifest is authentic.
func TestVerifyDeep_RefusesADowngradedAncestor(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 1560 chain a\n",
		"b.txt": "cargoship-test 1560 chain b\n",
	})
	const prefix = "downgrade1560chain"
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest"))
	touchFile(t, src, "c.txt", "cargoship-test 1560 chain c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest"))

	vs := encryptedVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0], vs[1]
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2.UploadID

	e.plantPlaintextManifest(t, prefix, v1.UploadID, "b.txt")

	out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	t.Log(out)
	require.Error(t, err, "verify --deep must refuse the chain:\n%s", out)
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	assert.NotContains(t, out, "Deep verification PASS")
}

// TestVerifyDeepAndRestore_KMSDataWithAPlaintextManifest pins the legal
// combination #1560 must keep: --kms-key-id without --encrypt-manifest
// writes a plaintext manifest, stored under the data key, beside SSE-KMS
// data. It verifies and restores as before.
func TestVerifyDeepAndRestore_KMSDataWithAPlaintextManifest(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 1560 legal a\n",
		"b.txt": "cargoship-test 1560 legal b\n",
	})
	const prefix = "kmsdata1560"
	_, err := e.upload(t, src, prefix, "--kms-key-id", key)
	require.NoError(t, err)
	id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

	out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")

	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	require.NoError(t, err, out)
	got, err := os.ReadFile(filepath.Join(dest, "b.txt"))
	require.NoError(t, err, out)
	assert.Equal(t, "cargoship-test 1560 legal b\n", string(got))
}
