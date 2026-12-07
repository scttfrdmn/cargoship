//go:build integration

package migration

import (
	"archive/tar"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestMigrate_ShardsCreatedAreTheChunksShards pins the #1798 review's N3:
// migrate reported --shard-count as the shards it created, though an archive
// with fewer chunks than that uses fewer shards. It reports the shards the
// stored manifest's chunks are in.
func TestMigrate_ShardsCreatedAreTheChunksShards(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })

	key := fmt.Sprintf("legacy/small-%d.tar.gz", time.Now().UnixNano())
	putTarGz(t, client, key, []entry{
		{tar.Header{Name: "data/a.txt", Typeflag: tar.TypeReg, Mode: 0o644}, "cargoship-test shards a\n"},
		{tar.Header{Name: "data/b.txt", Typeflag: tar.TypeReg, Mode: 0o644}, "cargoship-test shards b\n"},
	})
	prefix := fmt.Sprintf("shards-%d", time.Now().UnixNano())
	const shardCount = 8
	res, err := NewMigrator(&MigratorConfig{S3Client: client}).Migrate(ctx, &MigrateRequest{
		SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, key),
		Destination:   fmt.Sprintf("s3://%s/%s", migrateBucket, prefix),
		Region:        "us-east-1", TempDir: t.TempDir(), ShardCount: shardCount,
		SkipValidation: true, Quiet: true,
	})
	require.NoError(t, err)
	require.True(t, res.Success, "errors: %v", res.Errors)
	m, err := manifest.DownloadFromS3(ctx, client, migrateBucket, prefix, res.UploadID)
	require.NoError(t, err)

	require.Positive(t, m.TotalChunks, "migrate packs into chunks (#1811)")
	require.Less(t, len(m.Chunks), shardCount, "the archive must have fewer chunks than shards")
	var want []int
	seen := map[int]bool{}
	for _, c := range m.Chunks {
		if !seen[c.ShardID] {
			seen[c.ShardID] = true
			want = append(want, c.ShardID)
		}
	}
	assert.ElementsMatch(t, want, res.ShardIDs, "the shards the chunks are in")
	assert.Equal(t, len(want), res.ShardsCreated)
	assert.Less(t, res.ShardsCreated, shardCount, "not --shard-count")
	assert.Equal(t, m.TotalChunks, res.ChunksCreated)
}
