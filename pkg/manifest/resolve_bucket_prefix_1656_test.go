package manifest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResolveObjectKey_PathStyleURLWhenTheBucketIsThePrefix pins #1656: an
// uploader before v0.16.0 recorded a chunk's key as the SDK's
// result.Location, and a path-style URL there names the bucket before the
// key. With the bucket named like the prefix's first segment, the URL's path
// "data/data/uploads/…" looked already scoped under the prefix "data", so
// the bucket was kept and the chunk resolved to "data/data/uploads/…", which
// was never written: such an archive couldn't be restored.
func TestResolveObjectKey_PathStyleURLWhenTheBucketIsThePrefix(t *testing.T) {
	tests := []struct {
		name, prefix, bucket, s3Key, want string
	}{
		{"path-style, bucket is the prefix", "data", "data",
			"https://s3.us-east-1.amazonaws.com/data/data/uploads/u/shard-0/chunk-0.tar.zst", "data/uploads/u/shard-0/chunk-0.tar.zst"},
		{"path-style, a custom endpoint", "data", "data",
			"http://127.0.0.1:9000/data/data/uploads/u/shard-0/chunk-0.tar.zst", "data/uploads/u/shard-0/chunk-0.tar.zst"},
		{"path-style, bucket is the prefix's first segment", "data/sub", "data",
			"http://s3.amazonaws.com/data/data/sub/uploads/u/shard-0/chunk-0.tar.zst", "data/sub/uploads/u/shard-0/chunk-0.tar.zst"},
		{"path-style, bucket and prefix named uploads", "uploads", "uploads",
			"http://s3.amazonaws.com/uploads/uploads/uploads/u/shard-0/chunk-0.tar.zst", "uploads/uploads/u/shard-0/chunk-0.tar.zst"},
		{"path-style at the root of a bucket named uploads", "", "uploads",
			"http://s3.amazonaws.com/uploads/uploads/u/shard-0/chunk-0.tar.zst", "uploads/u/shard-0/chunk-0.tar.zst"},
		// Unchanged: a virtual-hosted URL's path is the key itself.
		{"virtual-hosted, bucket is the prefix", "data", "data",
			"https://data.s3.us-east-1.amazonaws.com/data/uploads/u/shard-0/chunk-0.tar.zst", "data/uploads/u/shard-0/chunk-0.tar.zst"},
		{"path-style, another bucket name", "data", "b",
			"http://s3.amazonaws.com/b/data/uploads/u/shard-0/chunk-0.tar.zst", "data/uploads/u/shard-0/chunk-0.tar.zst"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveObjectKey(tt.prefix, tt.bucket, tt.s3Key)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, got, ResolveObjectKey(tt.prefix, tt.bucket, got), "resolution is idempotent")
		})
	}
}

// TestDeepVerify_PathStyleURLWhenTheBucketIsThePrefix is #1656 as a
// v0.14/v0.15 archive: bucket "data", prefix "data", the chunk recorded by
// its path-style URL. verify --deep reads the chunk where it is.
func TestDeepVerify_PathStyleURLWhenTheBucketIsThePrefix(t *testing.T) {
	c0 := []byte("cargoship-test 1656 chunk")
	dl := &fakeDownloader{objects: map[string][]byte{"data/uploads/u/shard-0/chunk-0.tar.zst": c0}}
	m := &Manifest{
		Version: "1.0", Bucket: "data", Prefix: "data", UploadID: "u",
		ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks: []ChunkEntry{{
			ID: 0, S3Key: "https://s3.us-east-1.amazonaws.com/data/data/uploads/u/shard-0/chunk-0.tar.zst",
			Checksum: sha256hex(c0),
		}},
	}
	res, err := NewDeepVerifier(m, dl).VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.True(t, res.Passed(), "%+v", res.Chunks)
}
