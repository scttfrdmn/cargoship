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
// passed, exit 0, and the run failed in the compaction. Prune found it
// before anything is stored, in a dry run too, and refused, exit 1.
//
// The #2638 review, round 4: a trust flag's effect is per run. The
// compaction of a chain the flag let through is stored as the version's
// manifest was, not under its data's key, so no key needs showing: prune
// compacts it, and a read without the flag refuses it as before. Without
// the flag the chain is refused, with nothing changed.
//
// The #2697 review, round 3, 1: the backup is stored as v2's manifest is,
// under the dataset's key, and with the key of the data unshown, nothing
// shows that key to be the data's. So with the flag alone prune refuses,
// exit 1, with nothing changed, naming the key and --kms-key-id; with the
// key vouched for, it compacts as before.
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

	out, err := e.prune2614(t, prefix, v1.DatasetID, "--dry-run")
	t.Log(out)
	require.Error(t, err, "without the flag, a read refuses the data stored over:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Equal(t, before, e.keys(t, prefix), "nothing written or deleted")

	out, err = e.prune2614(t, prefix, v1.DatasetID, "--trust-plaintext-manifest")
	t.Log(out)
	require.Error(t, err, "the backup's key is one nothing shows to be the data's:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "the backup of its manifest would be stored as")
	assert.ErrorContains(t, err, "under KMS key "+key)
	assert.ErrorContains(t, err, "--kms-key-id "+key)
	assert.Equal(t, before, e.keys(t, prefix), "nothing written or deleted")

	// The #2638 review, round 5, B1: never under its data's key. v2's
	// manifest, which the flag let through, is under the dataset's key, and
	// the key of the compaction's data can't be shown, so it is stored with
	// SSE-S3.
	out, err = e.prune2614(t, prefix, v1.DatasetID, "--trust-plaintext-manifest", "--kms-key-id", key)
	t.Log(out)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload")
	assert.Empty(t, e.manifestSSEKey(t, prefix, v2.UploadID), "not under the key v2's manifest is under")
	h, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, v2.UploadID, manifest.ManifestFileNameGZ))})
	require.NoError(t, err)
	assert.Equal(t, types.ServerSideEncryptionAes256, h.ServerSideEncryption)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2.UploadID
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.Error(t, err, "a read without the flag refuses the compaction as it refused the chain:\n%s", out)
}
