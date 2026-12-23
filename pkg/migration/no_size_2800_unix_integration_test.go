//go:build integration && unix

package migration

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"strings"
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

// TestMigrate_AFilesystemThatReportsNoSizeIsUnknownNotFull pins the #2800
// review. A FUSE mount whose filesystem doesn't answer statfs reports 0
// blocks, 0 of them free (libfuse's zeros), which read as 0 bytes free:
// #2800 refused it, and #2736's limit, at least 1, stopped its extraction
// at the first byte. Neither is released, and v0.54.0 extracted there, so
// its free space is taken as unknown (errNoSize), as where it can't be read:
// migrate warns and extracts with no byte limit. A filesystem that reports a
// size and none free is refused, as #2800 does.
func TestMigrate_AFilesystemThatReportsNoSizeIsUnknownNotFull(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })

	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf, zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	tw := tar.NewWriter(enc)
	data := bytes.Repeat([]byte("cargoship-test 2800 no size .....\n"), 2048) // 68 KiB
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "data/a.txt", Mode: 0o644, Size: int64(len(data))}))
	_, err = tw.Write(data)
	require.NoError(t, err)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "data/empty.txt", Mode: 0o644, Size: 0}))
	require.NoError(t, tw.Close())
	require.NoError(t, enc.Close())
	key := fmt.Sprintf("legacy/nosize2800-%d.tar.zst", time.Now().UnixNano())
	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(migrateBucket), Key: aws.String(key), Body: bytes.NewReader(buf.Bytes()),
	})
	require.NoError(t, err)

	migrate := func(t *testing.T, blocks uint64, bavail, bsize int64) (*MigrateResult, string, error) {
		t.Helper()
		tempDir := t.TempDir()
		m := NewMigrator(&MigratorConfig{S3Client: client})
		var asked []string
		// What statfs reports, judged as getAvailableDiskSpace judges it.
		m.freeSpace = func(path string) (int64, error) {
			asked = append(asked, path)
			return freeBytes(path, blocks, bavail, bsize)
		}
		res, err := m.Migrate(ctx, &MigrateRequest{
			SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, key),
			Destination:   fmt.Sprintf("s3://%s/migrated-2800-nosize-%d", migrateBucket, time.Now().UnixNano()),
			Region:        "us-east-1", TempDir: tempDir, ShardCount: 2,
			SkipValidation: true, Quiet: true,
		})
		require.NotEmpty(t, asked, "the free space wasn't read")
		for _, p := range asked {
			assert.True(t, strings.HasPrefix(p, tempDir), "the free space was read at %s, not in %s", p, tempDir)
		}
		return res, tempDir, err
	}

	t.Run("no size, as libfuse reports", func(t *testing.T) {
		res, _, err := migrate(t, 0, 0, 512)
		require.NoError(t, err, "%s wasn't migrated where the filesystem reports no size", key)
		require.True(t, res.Success, "errors: %v", res.Errors)
		assert.EqualValues(t, 2, res.FilesExtracted)
		assert.EqualValues(t, len(data), res.BytesExtracted)
	})
	t.Run("a size, none free", func(t *testing.T) {
		_, tempDir, err := migrate(t, 1<<20, 0, 4096)
		require.Error(t, err, "%s migrated with no bytes free", key)
		assert.ErrorIs(t, err, extraction.ErrMaxBytes)
		assert.ErrorContains(t, err, "no bytes are free at "+tempDir)
	})

	// The #2800 review, finding 1: the estimate dropped errNoSize, so it said
	// migrate couldn't proceed, with 0 bytes free, where migrate warns and
	// extracts. It says the free space isn't known now, and that doesn't stop
	// the migration; free space that can't be read still does, as migrate
	// can't make its temp dir there either.
	t.Run("the estimate", func(t *testing.T) {
		source := &S3Location{Bucket: migrateBucket, Key: key}
		estimate := func(t *testing.T, free func(string) (int64, error)) *DryRunEstimate {
			t.Helper()
			tempDir := t.TempDir()
			m := NewMigrator(&MigratorConfig{S3Client: client})
			m.freeSpace = func(path string) (int64, error) {
				assert.Equal(t, tempDir, path, "the free space is read where the temp dir is made")
				return free(path)
			}
			est, err := m.EstimateMigration(ctx, &MigrateRequest{SourceArchive: "s3://" + migrateBucket + "/" + key,
				TempDir: tempDir, ShardCount: 2}, source)
			require.NoError(t, err)
			return est
		}

		est := estimate(t, func(path string) (int64, error) { return freeBytes(path, 0, 0, 512) })
		assert.True(t, est.CanProceed, "a filesystem with no size stopped the estimate: %v", est.Warnings)
		assert.Contains(t, est.DiskSpaceUnknown, "reports no size")
		assert.Zero(t, est.AvailableDiskSpace)
		assert.Contains(t, strings.Join(est.Warnings, "\n"), "isn't known")
		assert.NotContains(t, strings.Join(est.Warnings, "\n"), "Insufficient")

		est = estimate(t, func(string) (int64, error) { return 0, fmt.Errorf("cargoship-test 2800: statfs failed") })
		assert.False(t, est.CanProceed)
		assert.Contains(t, est.DiskSpaceUnknown, "statfs failed")
		assert.Contains(t, strings.Join(est.Warnings, "\n"), "can't be read: cargoship-test 2800: statfs failed")

		est = estimate(t, func(path string) (int64, error) { return freeBytes(path, 1<<20, 0, 4096) })
		assert.False(t, est.CanProceed, "a full disk")
		assert.Empty(t, est.DiskSpaceUnknown)
		assert.Contains(t, strings.Join(est.Warnings, "\n"), "Insufficient disk space")

		est = estimate(t, func(path string) (int64, error) { return freeBytes(path, 1<<20, 1<<18, 4096) })
		assert.True(t, est.CanProceed, "1 GiB free: %v", est.Warnings)
		assert.Empty(t, est.DiskSpaceUnknown)
	})
}
