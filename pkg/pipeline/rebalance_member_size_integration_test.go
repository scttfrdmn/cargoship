//go:build integration

package pipeline

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRebalance_MemberReadIsBoundedByTheManifest pins the rebalance half of
// #1430: rebalancing reads each file it moves into memory, and read as much
// as the member's tar header claimed. A chunk of a few KB whose member claims
// 64 MiB of zeros was read whole, though the manifest records 5 bytes. The
// read is now bounded by the recorded size, and a header that disagrees with
// it is refused before anything is read.
func TestRebalance_MemberReadIsBoundedByTheManifest(t *testing.T) {
	const claimed = 64 << 20
	bucket := os.Getenv("CARGOSHIP_TEST_BUCKET")
	if bucket == "" {
		bucket = "cargoship-pipeline-test"
	}
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx)
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = substrateURL != "" })

	var chunk bytes.Buffer
	enc, err := zstd.NewWriter(&chunk)
	require.NoError(t, err)
	tw := tar.NewWriter(enc)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "data.bin", Mode: 0o644, Size: claimed, Typeflag: tar.TypeReg}))
	zeros := make([]byte, 1<<20)
	for range claimed / len(zeros) {
		_, err = tw.Write(zeros)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, enc.Close())
	require.Less(t, chunk.Len(), 1<<20)

	prefix := fmt.Sprintf("rebalance-1430-%d", time.Now().UnixNano())
	key := "uploads/u/shard-0/chunk-0.tar.zst"
	full := prefix + "/" + key
	_, err = client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(full), Body: bytes.NewReader(chunk.Bytes())})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = client.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(full)})
	})

	files := []manifest.FileEntry{{Path: "data.bin", Size: 5, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}}
	got, _, err := downloadAndExtractFiles(ctx, client, bucket, full, nil, files, "zstd", manifest.ChunkDecodeBound{})
	require.Error(t, err, "a member claiming %d bytes was read for a 5-byte file (%d file(s) extracted)", claimed, len(got))
	assert.Contains(t, err.Error(), "manifest records 5")
}
