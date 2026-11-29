//go:build integration

package manifest

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newPrefixKeysBucket creates a fresh emulator bucket, since these tests write
// at the bucket root.
func newPrefixKeysBucket(t *testing.T) (string, *s3.Client) {
	t.Helper()
	if substrateURL == "" {
		t.Skip("writes at a bucket root; needs the emulator's throwaway buckets")
	}
	_, _, client := getTestConfig(t)
	bucket := fmt.Sprintf("prefix-keys-%d", time.Now().UnixNano())
	_, err := client.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String(bucket)})
	require.NoError(t, err)
	return bucket, client
}

func listedIDs(t *testing.T, client *s3.Client, bucket, prefix string) []string {
	t.Helper()
	ms, err := ListAllManifests(context.Background(), client, bucket, prefix)
	require.NoError(t, err)
	ids := make([]string, 0, len(ms))
	for _, m := range ms {
		ids = append(ids, m.UploadID)
	}
	sort.Strings(ids)
	return ids
}

func keyExists(t *testing.T, client *s3.Client, bucket, key string) bool {
	t.Helper()
	_, err := client.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	return err == nil
}

// TestManifestKeys_NormalizedPrefix pins #1012's writer half: a bucket-root
// manifest went to "/uploads/…" and a "p/" manifest to "p//uploads/…".
func TestManifestKeys_NormalizedPrefix(t *testing.T) {
	bucket, client := newPrefixKeysBucket(t)
	ctx := context.Background()
	for _, tc := range []struct{ prefix, id, want string }{
		{"", "u-root", "uploads/u-root/manifest.json.gz"},
		{"p/", "u-slash", "p/uploads/u-slash/manifest.json.gz"},
		{"/q", "u-lead", "q/uploads/u-lead/manifest.json.gz"},
	} {
		id := tc.id
		m := &Manifest{Version: ManifestVersion, UploadID: id, Bucket: bucket, Prefix: tc.prefix}
		require.NoError(t, m.UploadToS3(ctx, client, true))
		assert.True(t, keyExists(t, client, bucket, tc.want), "prefix %q: want the manifest at %q", tc.prefix, tc.want)
		got, err := DownloadFromS3(ctx, client, bucket, tc.prefix, id)
		require.NoError(t, err)
		assert.Equal(t, id, got.UploadID)
	}
	assert.Equal(t, []string{"u-root"}, listedIDs(t, client, bucket, ""))
	assert.Equal(t, []string{"u-slash"}, listedIDs(t, client, bucket, "p"))
	assert.Equal(t, []string{"u-slash"}, listedIDs(t, client, bucket, "p/"))
}

// TestManifestKeys_LegacyLocationsStayReadable: archives written before #1012
// keep their keys, so the readers and the lister must still find them.
func TestManifestKeys_LegacyLocationsStayReadable(t *testing.T) {
	bucket, client := newPrefixKeysBucket(t)
	ctx := context.Background()
	put := func(key string, m *Manifest) {
		t.Helper()
		data, err := m.ToJSONCompressed()
		require.NoError(t, err)
		_, err = client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader(data)})
		require.NoError(t, err)
	}
	put("/uploads/u-legacy-root/"+ManifestFileNameGZ, &Manifest{Version: ManifestVersion, UploadID: "u-legacy-root", Bucket: bucket})
	put("p//uploads/u-legacy-slash/"+ManifestFileNameGZ, &Manifest{Version: ManifestVersion, UploadID: "u-legacy-slash", Bucket: bucket, Prefix: "p/"})
	put("p//uploads/u-legacy-slash/"+PartialManifestFileNameGZ, &Manifest{Version: ManifestVersion, UploadID: "u-legacy-slash", Bucket: bucket, Prefix: "p/"})
	put("team/uploads/uploads/u-seg/"+ManifestFileNameGZ, &Manifest{Version: ManifestVersion, UploadID: "u-seg", Bucket: bucket, Prefix: "team/uploads"})

	assert.Equal(t, []string{"u-legacy-root"}, listedIDs(t, client, bucket, ""))
	assert.Equal(t, []string{"u-legacy-slash"}, listedIDs(t, client, bucket, "p"))
	assert.Equal(t, []string{"u-seg"}, listedIDs(t, client, bucket, "team/uploads"))

	for _, tc := range []struct{ prefix, id string }{{"", "u-legacy-root"}, {"p", "u-legacy-slash"}, {"p/", "u-legacy-slash"}} {
		m, err := DownloadFromS3(ctx, client, bucket, tc.prefix, tc.id)
		require.NoError(t, err, "prefix %q", tc.prefix)
		assert.Equal(t, tc.id, m.UploadID)
		m, err = DownloadFromS3WithDecryption(ctx, client, nil, bucket, tc.prefix, tc.id)
		require.NoError(t, err, "prefix %q, decryption-aware", tc.prefix)
		assert.Equal(t, tc.id, m.UploadID)
	}
	partial, err := DownloadPartialManifestFromS3(ctx, client, bucket, "p", "u-legacy-slash")
	require.NoError(t, err)
	assert.Equal(t, "u-legacy-slash", partial.UploadID)

	_, err = DownloadFromS3(ctx, client, bucket, "", "u-missing")
	require.Error(t, err)
	assert.True(t, IsNotFound(err), "a missing manifest is still not-found: %v", err)
}
