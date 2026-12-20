//go:build integration

package cmd

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// storeAgainAs2614 stores each of keys again in place as sse says, as a
// dataset whose bucket encrypts with aws:kms:dsse, or with a Bucket Key, is
// stored.
func (e *uploadEmulator) storeAgainAs2614(t *testing.T, sse manifest.StoredSSE, keys ...string) {
	t.Helper()
	ctx := context.Background()
	for _, k := range keys {
		body := e.objectBody(t, k)
		in := &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k), Body: bytes.NewReader(body),
			ServerSideEncryption: sse.Algorithm, SSEKMSKeyId: aws.String(sse.KMSKeyID)}
		if sse.BucketKey {
			in.BucketKeyEnabled = aws.Bool(true)
		}
		_, err := e.s3.PutObject(ctx, in)
		require.NoError(t, err, k)
	}
}

// storedAs2614 returns how the object at key is stored.
func (e *uploadEmulator) storedAs2614(t *testing.T, key string) manifest.StoredSSE {
	t.Helper()
	head, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(key)})
	require.NoError(t, err, key)
	return manifest.StoredSSEOf(head)
}

// TestPrune_StoresTheCompactionAsItsDataIsStored pins the #2638 review's
// sixth point: the key prune stores a compaction under was the key ID alone,
// so a dataset stored with aws:kms:dsse, or with an S3 Bucket Key, had its
// compaction, its backup, and the backup's checked copy stored as
// single-layer SSE-KMS with no Bucket Key. They are stored as its data is.
func TestPrune_StoresTheCompactionAsItsDataIsStored(t *testing.T) {
	for _, tc := range []struct {
		name string
		sse  func(key string) manifest.StoredSSE
	}{
		{name: "dual-layer", sse: func(key string) manifest.StoredSSE {
			return manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKmsDsse, KMSKeyID: key}
		}},
		{name: "with a Bucket Key", sse: func(key string) manifest.StoredSSE {
			return manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAwsKms, KMSKeyID: key, BucketKey: true}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			key := e.newKey(t)
			const prefix = "stored-as-2614"
			v1, v2 := e.keyedDataset2614(t, prefix, key)
			want := tc.sse(key)
			e.storeAgainAs2614(t, want, e.keys(t, prefix)...)
			require.Equal(t, want, e.storedAs2614(t, namedDataKeys2614(v2, prefix)[0]), "the emulator keeps it")

			out, err := e.prune2614(t, prefix, v1.DatasetID)
			require.NoError(t, err, out)
			current := manifest.UploadKey(prefix, v2.UploadID, manifest.ManifestFileNameGZ)
			assert.Equal(t, want, e.storedAs2614(t, current), "the compaction")
			assert.Equal(t, want, e.storedAs2614(t, current+preCompactBackupSuffix), "its backup, marked checked")
		})
	}
}

// TestPrune_RefusesUpFrontAKeyItCantShow pins the review's seventh point:
// the compaction found the key it stores under (DataKey) only once it began,
// and DataKey fails on data stored over since its manifest, which
// --trust-plaintext-manifest gets past in the chain's judgment. So a dry run
// passed, exit 0, and the run failed in the compaction. Prune finds it before
// anything is stored now, in a dry run too, and refuses, exit 1, with nothing
// changed.
func TestPrune_RefusesUpFrontAKeyItCantShow(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	const prefix = "stored-over-2614"
	v1, v2 := e.keyedDataset2614(t, prefix, key)
	// v2's own object stored over, outside KMS, after its manifest: S3
	// dates an object to the second.
	own := namedDataKeys2614(v2, prefix)
	require.Len(t, own, 1, "v2 holds c.txt alone")
	head, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, v2.UploadID, manifest.ManifestFileNameGZ))})
	require.NoError(t, err)
	time.Sleep(time.Until(aws.ToTime(head.LastModified).Add(1100 * time.Millisecond)))
	e.putObject(t, own[0], "cargoship-test 2614 stored over")
	before := e.keys(t, prefix)

	for _, dry := range []bool{true, false} {
		args := []string{"--trust-plaintext-manifest"}
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := e.prune2614(t, prefix, v1.DatasetID, args...)
		t.Log(out)
		require.Error(t, err, "dry run %v: the key the compaction is stored under can't be shown:\n%s", dry, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "refusing to prune dataset "+v1.DatasetID+", so nothing was changed: how to "+
			"store the compaction of kept version "+v2.UploadID+" can't be told")
		assert.NotContains(t, out, "Compacted upload")
		assert.Equal(t, before, e.keys(t, prefix), "dry run %v: nothing written or deleted", dry)
	}
}
