//go:build integration

package cmd

import (
	"bytes"
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// runManifestCmd runs verify or info on an upload URL in-process and returns
// what it printed.
func runManifestCmd(t *testing.T, c interface {
	SetArgs([]string)
	Execute() error
}, url string) (string, error) {
	t.Helper()
	c.SetArgs([]string{url, "--region", testRegion})
	var err error
	out := captureStdout(t, func() { err = c.Execute() })
	return out, err
}

// TestVerifyInfo_RefusePlantedPlaintextManifest pins #1039 end to end, the way
// the audit reproduced it: delete an --encrypt-manifest upload's encrypted
// manifest and plant a plaintext one listing fewer files. verify (and info)
// fell back to it and passed. They must refuse it, and say which form of
// manifest they read when they do read one.
func TestVerifyInfo_RefusePlantedPlaintextManifest(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	ctx := context.Background()
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test a\n",
		"b.txt": "cargoship-test b\n",
	})
	const prefix = "downgrade"
	_, err := e.upload(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest")
	require.NoError(t, err)
	id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

	out, err := runManifestCmd(t, NewVerifyCmd(), url)
	require.NoError(t, err, out)
	assert.Contains(t, out, "KMS envelope, authenticated", "verify says it read the encrypted manifest")
	out, err = runManifestCmd(t, NewInfoCmd(), url)
	require.NoError(t, err, out)
	assert.Contains(t, out, "KMS envelope, authenticated", "info says it read the encrypted manifest")

	// The attack: plant an edited copy as plaintext and delete the encrypted
	// manifest. Nothing authenticates a plaintext manifest, so the copy could
	// say anything consistent. UploadToS3 refuses to write it (#1001), so plant
	// it raw.
	m, err := manifest.DownloadFromS3WithDecryption(ctx, e.s3, e.kms, e.bucket, prefix, id)
	require.NoError(t, err)
	m.Hostname = "planted"
	planted, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(planted)})
	require.NoError(t, err)
	_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, manifest.EncryptedManifestFileNameGZ))})
	require.NoError(t, err)

	out, err = runManifestCmd(t, NewVerifyCmd(), url)
	require.Error(t, err, "verify must refuse the planted plaintext manifest:\n%s", out)
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
	assert.NotContains(t, out, "Validation: PASS")
	_, err = runManifestCmd(t, NewInfoCmd(), url)
	require.Error(t, err, "info must refuse the planted plaintext manifest")
	assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)

	// A genuine plaintext upload still verifies, and says it is plaintext.
	const plainPrefix = "plaintext"
	_, err = e.upload(t, src, plainPrefix)
	require.NoError(t, err)
	plainURL := "s3://" + e.bucket + "/" + plainPrefix + "/uploads/" + uploadIDFromKeys(t, plainPrefix, e.keys(t, plainPrefix))
	out, err = runManifestCmd(t, NewVerifyCmd(), plainURL)
	require.NoError(t, err, out)
	assert.Contains(t, out, "plaintext (not authenticated)")
	out, err = runManifestCmd(t, NewInfoCmd(), plainURL)
	require.NoError(t, err, out)
	assert.Contains(t, out, "plaintext (not authenticated)")
}
