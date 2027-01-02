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
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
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
// manifest went to "/uploads/…" and a "p/" manifest to "p//uploads/…". A
// manifest records its prefix's canonical spelling alone since #3168, and
// a prefix as typed, "p/" or "/q", reads it there.
func TestManifestKeys_NormalizedPrefix(t *testing.T) {
	bucket, client := newPrefixKeysBucket(t)
	ctx := context.Background()
	for _, tc := range []struct{ prefix, id, want string }{
		{"", "u-root", "uploads/u-root/manifest.json.gz"},
		{"p/", "u-slash", "p/uploads/u-slash/manifest.json.gz"},
		{"/q", "u-lead", "q/uploads/u-lead/manifest.json.gz"},
	} {
		id := tc.id
		canonical, _ := CanonicalPrefix(tc.prefix)
		m := &Manifest{Version: ManifestVersion, UploadID: id, Bucket: bucket, Prefix: canonical}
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

// TestManifestKeys_TheLocationsBefore1012AreNotRead pins #3167: a manifest
// a release before #1012 stored, at "/uploads/" for the bucket root or at
// "p//uploads/" for the prefix "p/", is below the format floor, and neither
// the readers nor the lister look there. A prefix with an uploads segment is
// still read where it stores its manifests. The bucket is versioned, which
// keeps the emulator's keys apart: it stores /uploads/… and uploads/… at one
// key in a bucket that isn't, as S3 doesn't (#2142).
func TestManifestKeys_TheLocationsBefore1012AreNotRead(t *testing.T) {
	bucket, client := newPrefixKeysBucket(t)
	ctx := context.Background()
	_, err := client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(bucket),
		VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}})
	require.NoError(t, err)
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

	assert.Empty(t, listedIDs(t, client, bucket, ""))
	assert.Empty(t, listedIDs(t, client, bucket, "p"))
	assert.Equal(t, []string{"u-seg"}, listedIDs(t, client, bucket, "team/uploads"))

	for _, tc := range []struct{ prefix, id string }{{"", "u-legacy-root"}, {"p", "u-legacy-slash"}, {"p/", "u-legacy-slash"}} {
		_, err := DownloadFromS3(ctx, client, bucket, tc.prefix, tc.id)
		assert.True(t, IsNotFound(err), "prefix %q: %v", tc.prefix, err)
		_, err = DownloadFromS3WithDecryption(ctx, client, nil, bucket, tc.prefix, tc.id)
		assert.True(t, IsNotFound(err), "prefix %q, decryption-aware: %v", tc.prefix, err)
	}
	_, err = DownloadPartialManifestFromS3(ctx, client, bucket, "p", "u-legacy-slash")
	assert.True(t, IsNotFound(err), "the partial manifest: %v", err)
	m, err := DownloadFromS3(ctx, client, bucket, "team/uploads", "u-seg")
	require.NoError(t, err)
	assert.Equal(t, "u-seg", m.UploadID)
}
