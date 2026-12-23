//go:build integration

package migration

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

	"github.com/scttfrdmn/cargoship/pkg/extraction"
)

// TestMigrate_NoFreeInodesIsRefusedBeforeExtracting pins the #2757 review,
// round 4. With no inodes free at the temp dir of a filesystem with a fixed
// table (ext4), the entry limit, 90% of them and at least 1, was 1, so the
// extraction created its first entry, which the filesystem refused with a
// raw ENOSPC. migrate now refuses before it extracts, with the entry
// limit's error and what to do. The inodes are faked, so here the
// filesystem has room for the archive's one file, which migrated. Round 6:
// a filesystem of a type migrate doesn't know that reports a count and none
// free, as many FUSE, network and overlay mounts do, still creates files,
// and the archive extracts there, each entry counting a block.
func TestMigrate_NoFreeInodesIsRefusedBeforeExtracting(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })

	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf, zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	tw := tar.NewWriter(enc)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "f.txt", Mode: 0o644, Size: 1}))
	_, err = tw.Write([]byte{'x'})
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, enc.Close())
	key := fmt.Sprintf("legacy/noinodes2757-%d.tar.zst", time.Now().UnixNano())
	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(migrateBucket), Key: aws.String(key), Body: bytes.NewReader(buf.Bytes()),
	})
	require.NoError(t, err)

	t.Run("of a type migrate doesn't know", func(t *testing.T) {
		m := NewMigrator(&MigratorConfig{S3Client: client})
		m.blockSize = func(string) (int64, error) { return 4 << 10, nil } // #2761: whatever the host's filesystem
		m.freeSpace = func(string) (int64, error) { return 1 << 30, nil }
		m.inodeStat = func(string) (uint64, uint64, inodeKind, error) { return 1000000, 0, inodesUnknown, nil }
		res, err := m.Migrate(ctx, &MigrateRequest{
			SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, key),
			Destination:   fmt.Sprintf("s3://%s/migrated-2757-unknown-%d", migrateBucket, time.Now().UnixNano()),
			Region:        "us-east-1", TempDir: t.TempDir(), ShardCount: 2,
			SkipValidation: true, Quiet: true,
		})
		require.NoError(t, err, "%s wasn't migrated where a type migrate doesn't know reports no inode free", key)
		require.True(t, res.Success, "errors: %v", res.Errors)
		assert.EqualValues(t, 1, res.FilesExtracted)
	})

	tempDir := t.TempDir()
	prefix := fmt.Sprintf("migrated-2757-noinodes-%d", time.Now().UnixNano())
	m := NewMigrator(&MigratorConfig{S3Client: client})
	m.blockSize = func(string) (int64, error) { return 4 << 10, nil } // #2761: whatever the host's filesystem
	m.freeSpace = func(string) (int64, error) { return 1 << 30, nil }
	m.inodeStat = func(string) (uint64, uint64, inodeKind, error) { return 1 << 20, 0, inodesFixed, nil }
	_, err = m.Migrate(ctx, &MigrateRequest{
		SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, key),
		Destination:   fmt.Sprintf("s3://%s/%s", migrateBucket, prefix),
		Region:        "us-east-1", TempDir: tempDir, ShardCount: 2,
		SkipValidation: true, Quiet: true,
	})
	require.Error(t, err, "%s migrated with no inodes free", key)
	assert.ErrorIs(t, err, extraction.ErrMaxEntries)
	for _, want := range []string{key, tempDir, "no inodes are free", "--temp-dir"} {
		assert.Contains(t, err.Error(), want)
	}
	left, rerr := os.ReadDir(tempDir)
	require.NoError(t, rerr)
	assert.Empty(t, left, "the refused extraction left its temp dir")
	out, lerr := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(migrateBucket), Prefix: aws.String(prefix + "/")})
	require.NoError(t, lerr)
	assert.Zero(t, aws.ToInt32(out.KeyCount), "the refused migration stored objects")
}
