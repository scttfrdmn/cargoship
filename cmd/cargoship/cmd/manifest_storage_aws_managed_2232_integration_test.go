//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestReaders_RefuseAPlaintextHeadUnderTheAWSManagedKey pins #2232. The
// guard accepted a plaintext version whose own data and manifest are stored
// under one KMS key, whichever key that is, and any principal of the account
// that may write to the bucket may store objects under the AWS managed aws/s3
// key through S3 (an aws:kms write that names no key). So one that can't use
// the dataset's key replaced v2's encrypted manifest with a plaintext one
// under aws/s3 that tombstones b.txt, beside v2's data stored again under
// aws/s3: verify --deep passed, and restore exited 0 without b.txt.
//
// v2 builds on v1, whose manifest is encrypted, and no CargoShip writer
// stores a plaintext version over an encrypted one since v0.52.0. So it is
// judged against v1's data, under the dataset's key, and refused.
func TestReaders_RefuseAPlaintextHeadUnderTheAWSManagedKey(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 2232 a\n",
		"b.txt": "cargoship-test 2232 b\n",
	})
	const prefix = "awsmanaged2232"
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest"))
	touchFile(t, src, "c.txt", "cargoship-test 2232 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest"))
	vs := encryptedVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1, v2 := vs[0], vs[1]
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2.UploadID

	ctx := context.Background()
	awsManaged := func(k string, body []byte) {
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
			Body: bytes.NewReader(body), ServerSideEncryption: types.ServerSideEncryptionAwsKms})
		require.NoError(t, err)
	}
	sealed := manifest.UploadKey(prefix, v2.UploadID, manifest.EncryptedManifestFileNameGZ)
	for _, k := range e.keysUnder(t, prefix, v2.UploadID) {
		if strings.HasSuffix(k, "/"+manifest.EncryptedManifestFileNameGZ) {
			continue
		}
		out, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		body, err := io.ReadAll(out.Body)
		_ = out.Body.Close()
		require.NoError(t, err)
		awsManaged(k, body)
	}
	planted := *v2
	planted.Encryption = nil
	planted.DeletedPaths = append(append([]string(nil), v2.DeletedPaths...), pathOf(t, v1, "b.txt"))
	body, err := planted.ToJSONCompressed()
	require.NoError(t, err)
	awsManaged(manifest.UploadKey(prefix, v2.UploadID, manifest.ManifestFileNameGZ), body)
	e.deleteKeys(t, sealed)

	assertEveryReaderRefuses(t, url, "a.txt")
}
