//go:build integration

package manifest

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIfUnchanged_AConditionThatCantApplyFails pins #2090. An IfUnchanged
// write whose condition couldn't be applied to it, as the read was of another
// bucket, or of a key a read of the manifest doesn't try after the one the
// write stores, was sent as a plain write. A prune of a dataset copied from
// one bucket to another stored its undo, unconditionally, over the manifest in
// the bucket the copy records. Now it fails, and nothing is sent: the object
// at the key is the one there before, and RecordSent records nothing.
func TestIfUnchanged_AConditionThatCantApplyFails(t *testing.T) {
	bucket, client := newPrefixKeysBucket(t)
	elsewhere, _ := newPrefixKeysBucket(t)
	ctx := context.Background()
	const id = "u-2090"
	current := UploadKey("p", id, ManifestFileNameGZ)
	m := &Manifest{Version: ManifestVersion, UploadID: id, Bucket: bucket, Prefix: "p", SourcePath: "/cargoship-test-2090/read"}
	var stored SentObject
	require.NoError(t, m.UploadToS3(ctx, client, true, RecordSent(&stored)))
	read, ok, err := stored.Source(ctx, client)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotEmpty(t, read.ETag, "the emulator gives an ETag")

	for _, tc := range []struct {
		name string
		// at is the bucket the write stores, which m records.
		at  string
		src ManifestSource
	}{
		{"a manifest that records another bucket than the one read", elsewhere, read},
		{"a read in another bucket", bucket, ManifestSource{Bucket: elsewhere, Key: current, ETag: read.ETag}},
		{"a read of another upload's manifest", bucket,
			ManifestSource{Bucket: bucket, Key: UploadKey("p", "u-2090-other", ManifestFileNameGZ), ETag: read.ETag}},
		{"a read of a key a read of the manifest tries before the one stored", bucket,
			ManifestSource{Bucket: bucket, Key: UploadKey("p", id, EncryptedManifestFileNameGZ), ETag: read.ETag}},
		// #3150: and a read of the key the write stores that got no ETag,
		// which left the write nothing to be on condition of.
		{"a read of the key the write stores, with no ETag", bucket, ManifestSource{Bucket: bucket, Key: current}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Another writer's manifest is at the key the write stores.
			theirs := *m
			theirs.Bucket, theirs.SourcePath = tc.at, "/cargoship-test-2090/theirs"
			require.NoError(t, theirs.UploadToS3(ctx, client, true))
			before := headETag(t, client, tc.at, current)

			ours := *m
			ours.Bucket, ours.SourcePath = tc.at, "/cargoship-test-2090/ours"
			var sent SentObject
			err := ours.UploadToS3(ctx, client, true, IfUnchanged(tc.src), RecordSent(&sent))

			assert.Equal(t, before, headETag(t, client, tc.at, current),
				"the write was sent as a plain one, and replaced another writer's manifest")
			require.ErrorIs(t, err, ErrConditionNotApplicable)
			assert.Contains(t, err.Error(), "s3://"+tc.at+"/"+current, "the error names the key the write stores")
			assert.Contains(t, err.Error(), "s3://"+tc.src.Bucket+"/"+tc.src.Key, "and the read")
			assert.Empty(t, sent.Key, "nothing was sent, so RecordSent records nothing")
			assert.ErrorIs(t, tc.src.CheckRewrite(&ours, false), ErrConditionNotApplicable,
				"a caller is told before it does the work the write records")
		})
	}
}

func headETag(t *testing.T, client *s3.Client, bucket, key string) string {
	t.Helper()
	head, err := client.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	require.NoError(t, err)
	return aws.ToString(head.ETag)
}
