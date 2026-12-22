//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_ATrustedCompactionOverSeveralKeysIsntUnderOneOfThem pins the
// #2638 review, round 8, 1: of a chain --trust-plaintext-manifest let a
// version of through, whose data is under more than one KMS key and whose
// compaction vouches for none of it (its version stored no data, as a
// deletion-only sync writes one), prune stored the compaction as that
// version's manifest is stored, with no check of its key. Here v1's data is
// under K1, v2's under K2, and v2's manifest is stored again under K1, which
// a read refuses. The compaction of v3 was stored under K1, so every read
// after judged the data under K1 by the key the compaction is under, and
// served it with no flag. It is stored with SSE-S3 now, which a read without
// the flag refuses.
func TestPrune_ATrustedCompactionOverSeveralKeysIsntUnderOneOfThem(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	k1, k2 := e.newKey(t), e.newKey(t)
	const prefix = "trusted-several-keys-2638"
	src, dataset := e.rotatedDataset2638(t, prefix, k1, k2)
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--track-deletes"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	v2, v3 := vs[1], vs[2]
	require.Empty(t, v3.Files, "a deletion-only version")
	v2Key := manifest.UploadKey(prefix, v2.UploadID, manifest.ManifestFileNameGZ)
	_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(v2Key),
		Body: bytes.NewReader(e.objectBody(t, v2Key)), ServerSideEncryption: types.ServerSideEncryptionAwsKms,
		SSEKMSKeyId: aws.String(k1)})
	require.NoError(t, err)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v3.UploadID
	out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.Error(t, err, "a read refuses v2, stored under another key than its data:\n%s", out)

	out, err = e.prune2614(t, prefix, dataset, "--trust-plaintext-manifest")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "trusted on request")
	require.Contains(t, out, "Compacted upload")
	h, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, v3.UploadID, manifest.ManifestFileNameGZ))})
	require.NoError(t, err)
	assert.Equal(t, types.ServerSideEncryptionAes256, h.ServerSideEncryption,
		"not under a key of the data it names (under %s)", aws.ToString(h.SSEKMSKeyId))
	assert.Empty(t, aws.ToString(h.SSEKMSKeyId))
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.Error(t, err, "a read without the flag refuses the compaction, as it refused v2:\n%s", out)
}
