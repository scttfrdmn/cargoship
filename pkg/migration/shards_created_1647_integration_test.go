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

// TestMigrate_ShardsCreatedIsZeroInDirectMode pins #1647's migrate counts: an
// archive small enough for automatic direct mode is stored one object per
// file, in no chunk and no shard. The result said it made --shard-count
// shards, and a chunk for each batch of files the direct uploader stored.
// With PackChunks, the archive is packed into chunks.
func TestMigrate_ShardsCreatedIsZeroInDirectMode(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })

	for _, pack := range []bool{false, true} {
		t.Run(fmt.Sprintf("PackChunks=%v", pack), func(t *testing.T) {
			key := fmt.Sprintf("legacy/small-%d.tar.gz", time.Now().UnixNano())
			putTarGz(t, client, key, []entry{
				{tar.Header{Name: "data/a.txt", Typeflag: tar.TypeReg, Mode: 0o644}, "cargoship-test shards a\n"},
				{tar.Header{Name: "data/b.txt", Typeflag: tar.TypeReg, Mode: 0o644}, "cargoship-test shards b\n"},
			})
			prefix := fmt.Sprintf("shards-%v-%d", pack, time.Now().UnixNano())
			res, err := NewMigrator(&MigratorConfig{S3Client: client}).Migrate(ctx, &MigrateRequest{
				SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, key),
				Destination:   fmt.Sprintf("s3://%s/%s", migrateBucket, prefix),
				Region:        "us-east-1", TempDir: t.TempDir(), ShardCount: 4, PackChunks: pack,
				SkipValidation: true, Quiet: true,
			})
			require.NoError(t, err)
			require.True(t, res.Success, "errors: %v", res.Errors)
			m, err := manifest.DownloadFromS3(ctx, client, migrateBucket, prefix, res.UploadID)
			require.NoError(t, err)

			if !pack {
				require.Zero(t, m.TotalChunks, "a tree this small goes direct")
				assert.Zero(t, res.ChunksCreated, "a direct-mode upload makes no chunk")
				assert.Zero(t, res.ShardsCreated, "a direct-mode upload uses no shard")
				return
			}
			require.Positive(t, m.TotalChunks, "PackChunks packs the tree into chunks")
			assert.Equal(t, m.TotalChunks, res.ChunksCreated)
			assert.Equal(t, 4, res.ShardsCreated)
		})
	}
}
