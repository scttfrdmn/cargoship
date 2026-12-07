//go:build integration

package migration

import (
	"archive/tar"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestMigrate_SmallArchiveIsChunked pins #1811: with the defaults, a small
// archive was stored as one object per file, in no shard, while migrate's
// help says it re-uploads an archive as compressed, sharded chunks. It now
// packs into chunks, whatever the archive's size.
func TestMigrate_SmallArchiveIsChunked(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })

	key := fmt.Sprintf("legacy/small-%d.tar.gz", time.Now().UnixNano())
	putTarGz(t, client, key, []entry{
		{tar.Header{Name: "data/a.txt", Typeflag: tar.TypeReg, Mode: 0o644}, "cargoship-test 1811 a"},
		{tar.Header{Name: "data/b.txt", Typeflag: tar.TypeReg, Mode: 0o644}, "cargoship-test 1811 b"},
	})
	prefix := fmt.Sprintf("migrated-small-%d", time.Now().UnixNano())
	res, err := NewMigrator(&MigratorConfig{S3Client: client}).Migrate(ctx, &MigrateRequest{
		SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, key),
		Destination:   fmt.Sprintf("s3://%s/%s", migrateBucket, prefix),
		Region:        "us-east-1", TempDir: t.TempDir(), ShardCount: 8, // the CLI's default
		SkipValidation: true, Quiet: true,
	})
	require.NoError(t, err)
	require.True(t, res.Success, "errors: %v", res.Errors)

	m, err := manifest.DownloadFromS3(ctx, client, migrateBucket, prefix, res.UploadID)
	require.NoError(t, err)
	require.Len(t, m.Files, 2)
	assert.Positive(t, m.TotalChunks, "the files are packed into chunks, not stored as direct objects")
	assert.Positive(t, res.ChunksCreated)
	assert.EqualValues(t, res.ChunksCreated, res.ObjectsStored, "the objects stored are the chunks")

	out, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(migrateBucket), Prefix: aws.String(prefix + "/")})
	require.NoError(t, err)
	keys := keysOf(out.Contents)
	for _, k := range keys {
		assert.NotContains(t, k, "/files/", "a direct object")
	}
	assert.True(t, slices.ContainsFunc(keys, func(k string) bool { return strings.Contains(k, "/shard-") }),
		"no chunk under a shard prefix: %v", keys)
}

// keysOf returns the keys of objects.
func keysOf(objects []types.Object) []string {
	keys := make([]string, 0, len(objects))
	for _, o := range objects {
		keys = append(keys, aws.ToString(o.Key))
	}
	return keys
}
