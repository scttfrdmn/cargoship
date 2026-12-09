//go:build integration

package manifest

import (
	"bytes"
	"context"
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
	require.True(t, src.GuardsWriteOf(m, false))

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

// TestGuardsWriteOf pins #1852's first nit: a rewrite on a read with no ETag
// is a plain write, which a caller says it can't check. A read at a legacy
// key needs none: the write goes where the read found nothing.
func TestGuardsWriteOf(t *testing.T) {
	bucket, client := newPrefixKeysBucket(t)
	ctx := context.Background()
	m := &Manifest{Version: ManifestVersion, UploadID: "u-guard", Bucket: bucket, Prefix: "p"}
	current := UploadKey("p", "u-guard", ManifestFileNameGZ)
	for _, tc := range []struct {
		name      string
		src       ManifestSource
		encrypted bool
		want      bool
	}{
		{"read at the key, with its ETag", ManifestSource{Bucket: bucket, Key: current, ETag: `"e"`}, false, true},
		{"read at the key, with no ETag", ManifestSource{Bucket: bucket, Key: current}, false, false},
		{"read at a legacy key, with no ETag", ManifestSource{Bucket: bucket, Key: "p//uploads/u-guard/" + ManifestFileNameGZ}, false, true},
		// #2090: the write isn't sent (ErrConditionNotApplicable), so it
		// isn't a plain one.
		{"read in another bucket", ManifestSource{Bucket: "other", Key: current, ETag: `"e"`}, false, true},
		{"read at another upload's key", ManifestSource{Bucket: bucket, Key: UploadKey("p", "u-other", ManifestFileNameGZ)}, false, true},
		// The read tried the encrypted key first and found nothing there.
		{"an encrypted write where the read found a plaintext manifest", ManifestSource{Bucket: bucket, Key: current}, true, true},
		{"an encrypted read and write, with its ETag",
			ManifestSource{Bucket: bucket, Key: UploadKey("p", "u-guard", EncryptedManifestFileNameGZ), ETag: `"e"`}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.src.GuardsWriteOf(m, tc.encrypted))
		})
	}
	// What GuardsWriteOf says false of is a plain write: it replaces another
	// writer's manifest.
	require.NoError(t, m.UploadToS3(ctx, client, true))
	other := *m
	other.SourcePath = "/cargoship-test-1853/other"
	_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(current), Body: bytes.NewReader([]byte("cargoship-test"))})
	require.NoError(t, err)
	require.NoError(t, other.UploadToS3(ctx, client, true, IfUnchanged(ManifestSource{Bucket: bucket, Key: current})))
}
