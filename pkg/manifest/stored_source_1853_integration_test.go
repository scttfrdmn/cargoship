//go:build integration

package manifest

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSentObjectSource pins the read-back a rewrite of a manifest a write
// stored starts from (#1853): the object at the key, with its ETag, when it
// is the one the write sent, so the rewrite is stored only if it is still
// there; and nothing to condition on when another writer replaced it.
func TestSentObjectSource(t *testing.T) {
	bucket, client := newPrefixKeysBucket(t)
	ctx := context.Background()
	m := &Manifest{Version: ManifestVersion, UploadID: "u-src", Bucket: bucket, Prefix: "p", SourcePath: "/cargoship-test-1853"}
	var sent SentObject
	require.NoError(t, m.UploadToS3(ctx, client, true, RecordSent(&sent)))

	src, ok, err := sent.Source(ctx, client)
	require.NoError(t, err)
	require.True(t, ok, "the object at the key is the one the write sent")
	assert.Equal(t, sent.Key, src.Key)
	assert.NotEmpty(t, src.ETag)
	require.NoError(t, src.CheckRewrite(m, false))

	// A rewrite on that source is stored while the object is there...
	m.SourcePath = "/cargoship-test-1853/annotated"
	require.NoError(t, m.UploadToS3(ctx, client, true, IfUnchanged(src)))
	// ... and the source of the first write is no longer the object there.
	_, ok, err = sent.Source(ctx, client)
	require.NoError(t, err)
	assert.False(t, ok, "another write replaced the object")
	m.SourcePath = "/cargoship-test-1853/again"
	err = m.UploadToS3(ctx, client, true, IfUnchanged(src))
	assert.ErrorIs(t, err, ErrManifestChanged)

	_, err = client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(sent.Key)})
	require.NoError(t, err)
	_, ok, err = sent.Source(ctx, client)
	assert.False(t, ok)
	assert.True(t, IsNotFound(err), "no object at the key: %v", err)
}

// TestCheckRewrite pins #3150. A rewrite on a read of the key it stores
// that got no ETag was a plain write, of which a caller warned (#1852), and
// it replaced another writer's manifest. CheckRewrite says why such a write
// is refused, as it says of one whose condition can't apply (#2090), and the
// write is refused before anything is sent. #3167: a read at the key before
// #1012, which a read no longer tries, is refused as another upload's is.
func TestCheckRewrite(t *testing.T) {
	bucket, client := newPrefixKeysBucket(t)
	ctx := context.Background()
	m := &Manifest{Version: ManifestVersion, UploadID: "u-guard", Bucket: bucket, Prefix: "p"}
	current := UploadKey("p", "u-guard", ManifestFileNameGZ)
	for _, tc := range []struct {
		name      string
		src       ManifestSource
		encrypted bool
		refused   string // what the refusal says; "" for none
	}{
		{"read at the key, with its ETag", ManifestSource{Bucket: bucket, Key: current, ETag: `"e"`}, false, ""},
		{"read at the key, with no ETag", ManifestSource{Bucket: bucket, Key: current}, false,
			"the write stores s3://" + bucket + "/" + current + ", where the manifest was read, but the store gave no " +
				"ETag for it when it was read"},
		{"read at the key before #1012, with no ETag", ManifestSource{Bucket: bucket, Key: "p//uploads/u-guard/" + ManifestFileNameGZ},
			false, "which a read of it doesn't try after that key"},
		// #2090: the write isn't sent either.
		{"read in another bucket", ManifestSource{Bucket: "other", Key: current, ETag: `"e"`}, false, "in another bucket"},
		{"read at another upload's key", ManifestSource{Bucket: bucket, Key: UploadKey("p", "u-other", ManifestFileNameGZ)}, false,
			"which a read of it doesn't try after that key"},
		// The read tried the encrypted key first and found nothing there.
		{"an encrypted write where the read found a plaintext manifest", ManifestSource{Bucket: bucket, Key: current}, true, ""},
		{"an encrypted read and write, with its ETag",
			ManifestSource{Bucket: bucket, Key: UploadKey("p", "u-guard", EncryptedManifestFileNameGZ), ETag: `"e"`}, true, ""},
		{"an encrypted read and write, with no ETag",
			ManifestSource{Bucket: bucket, Key: UploadKey("p", "u-guard", EncryptedManifestFileNameGZ)}, true,
			"but the store gave no ETag for it when it was read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.src.CheckRewrite(m, tc.encrypted)
			if tc.refused == "" {
				assert.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrConditionNotApplicable)
			assert.Contains(t, err.Error(), tc.refused)
		})
	}
	// What CheckRewrite refuses isn't sent: another writer's object stays.
	require.NoError(t, m.UploadToS3(ctx, client, true))
	other := *m
	other.SourcePath = "/cargoship-test-3150/other"
	theirs := []byte("cargoship-test 3150 another writer's manifest")
	_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(current), Body: bytes.NewReader(theirs)})
	require.NoError(t, err)
	var sent SentObject
	err = other.UploadToS3(ctx, client, true, IfUnchanged(ManifestSource{Bucket: bucket, Key: current}), RecordSent(&sent))
	require.ErrorIs(t, err, ErrConditionNotApplicable)
	assert.Contains(t, err.Error(), "gave no ETag")
	assert.Empty(t, sent.Key, "nothing was sent")
	got, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(current)})
	require.NoError(t, err)
	defer func() { _ = got.Body.Close() }()
	body, err := io.ReadAll(got.Body)
	require.NoError(t, err)
	assert.Equal(t, theirs, body, "the other writer's object is the one there")
}
