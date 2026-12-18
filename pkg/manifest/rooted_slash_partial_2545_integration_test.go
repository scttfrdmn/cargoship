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

// TestDownloadRootedPartialManifestUnder_TheTrailingSlash pins the partial
// manifest read delete's guard makes under /x//uploads/ (#2545), where a sync
// before v0.44.0 to s3://b//x/ stored the partial manifest of a run it was
// interrupted in.
func TestDownloadRootedPartialManifestUnder_TheTrailingSlash(t *testing.T) {
	ctx := context.Background()
	const id = "20261217-2545"
	bucket, client := newPrefixKeysBucket(t)
	m := &Manifest{Version: "2.2", UploadID: id, Bucket: bucket, Prefix: "/x/", SourcePath: "/src"}
	data, err := m.ToJSON()
	require.NoError(t, err)
	gz, err := gzipBytes(data)
	require.NoError(t, err)
	_, err = client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket),
		Key: aws.String("/x//uploads/" + id + "/" + PartialManifestFileNameGZ), Body: bytes.NewReader(gz)})
	require.NoError(t, err)

	got, err := DownloadRootedPartialManifestUnder(ctx, client, nil, bucket, "x", "/x//uploads/", id)
	require.NoError(t, err)
	assert.Equal(t, "/x/", got.Prefix)
	_, err = DownloadRootedPartialManifest(ctx, client, nil, bucket, "x", id)
	assert.True(t, isNotFound(err), "the partial manifest isn't under /x/uploads/: %v", err)
	_, err = DownloadRootedPartialManifestUnder(ctx, client, nil, bucket, "", "", id)
	assert.True(t, isNotFound(err), "%v", err)
}
