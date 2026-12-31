//go:build integration

package manifest

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIfUnchanged pins the conditional rewrite of the #1791 review round 2:
// a write with IfUnchanged(src) is stored only if the manifest is the one
// src read. Two balances of one upload each stored theirs, and the last one's
// left the other's new chunks named by nothing.
func TestIfUnchanged(t *testing.T) {
	bucket, client := newPrefixKeysBucket(t)
	ctx := context.Background()
	const prefix = "p"
	version := func(id, tag string) *Manifest {
		return &Manifest{Version: ManifestVersion, UploadID: id, Bucket: bucket, Prefix: prefix,
			SourcePath: "/cargoship-test-1791/" + tag}
	}
	read := func(t *testing.T, id string) ManifestSource {
		t.Helper()
		_, src, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, prefix, id, DownloadOptions{ETag: true})
		require.NoError(t, err)
		require.NotEmpty(t, src.ETag, "a read with DownloadOptions.ETag records it")
		return src
	}
	stored := func(t *testing.T, id string) string {
		t.Helper()
		m, err := DownloadFromS3(ctx, client, bucket, prefix, id)
		require.NoError(t, err)
		return strings.TrimPrefix(m.SourcePath, "/cargoship-test-1791/")
	}

	t.Run("unchanged since the read", func(t *testing.T) {
		const id = "u-same"
		require.NoError(t, version(id, "v1").UploadToS3(ctx, client, true))
		src := read(t, id)
		require.NoError(t, version(id, "v2").UploadToS3(ctx, client, true, IfUnchanged(src)))
		assert.Equal(t, "v2", stored(t, id))
		// A retry of that write, whose first attempt's response was lost, finds
		// its own bytes and succeeds.
		require.NoError(t, version(id, "v2").UploadToS3(ctx, client, true, IfUnchanged(src)))
	})

	t.Run("another writer stored it since the read", func(t *testing.T) {
		const id = "u-changed"
		require.NoError(t, version(id, "v1").UploadToS3(ctx, client, true))
		src := read(t, id)
		require.NoError(t, version(id, "other").UploadToS3(ctx, client, true))
		err := version(id, "v2").UploadToS3(ctx, client, true, IfUnchanged(src))
		require.ErrorIs(t, err, ErrManifestChanged)
		assert.Equal(t, "other", stored(t, id), "the other writer's manifest stays")
	})

	t.Run("deleted since the read", func(t *testing.T) {
		const id = "u-deleted"
		require.NoError(t, version(id, "v1").UploadToS3(ctx, client, true))
		src := read(t, id)
		_, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(src.Key)})
		require.NoError(t, err)
		err = version(id, "v2").UploadToS3(ctx, client, true, IfUnchanged(src))
		require.ErrorIs(t, err, ErrManifestChanged)
		assert.False(t, keyExists(t, client, bucket, src.Key), "nothing is stored")
	})

	t.Run("read at a legacy key", func(t *testing.T) {
		const id = "u-legacy"
		data, err := version(id, "v1").ToJSONCompressed()
		require.NoError(t, err)
		legacy := "p//uploads/" + id + "/" + ManifestFileNameGZ
		_, err = client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(legacy), Body: bytes.NewReader(data)})
		require.NoError(t, err)
		src := read(t, id)
		require.Equal(t, legacy, src.Key)
		// The read found nothing at the current key, so the write stores
		// there only if that is still so.
		require.NoError(t, version(id, "v2").UploadToS3(ctx, client, true, IfUnchanged(src)))
		assert.Equal(t, "v2", stored(t, id))
		err = version(id, "v3").UploadToS3(ctx, client, true, IfUnchanged(src))
		require.ErrorIs(t, err, ErrManifestChanged)
		assert.Equal(t, "v2", stored(t, id))
	})

	// #3150: it was a plain write, which replaced the other writer's
	// manifest. It is refused now, and nothing is sent.
	t.Run("a source with no ETag is refused", func(t *testing.T) {
		const id = "u-noetag"
		require.NoError(t, version(id, "v1").UploadToS3(ctx, client, true))
		_, src, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, prefix, id, DownloadOptions{})
		require.NoError(t, err)
		assert.Empty(t, src.ETag, "a read without DownloadOptions.ETag leaves it empty")
		require.NoError(t, version(id, "other").UploadToS3(ctx, client, true))
		err = version(id, "v2").UploadToS3(ctx, client, true, IfUnchanged(src))
		require.ErrorIs(t, err, ErrConditionNotApplicable)
		assert.Equal(t, "other", stored(t, id))
	})
}
