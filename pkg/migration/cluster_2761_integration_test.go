//go:build integration

package migration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/extraction"
)

// TestMigrate_ATinyFileCountsTheFilesystemsCluster pins #2761. migrate
// counted an extraction's files in 4 KiB blocks whatever the filesystem at
// its temp dir, so on an exFAT drive with 128 KiB clusters an archive of
// many 1-byte files passed the limit, 90% of the free space, at 1/32 of
// what they take, and the disk filled. migrate counts them in the
// filesystem's allocation unit now, where it trusts the filesystem's report
// of it (getBlockSize), and in 4 KiB at least, so the same archive stops at
// the limit there, and extracts where the unit is 4 KiB, smaller, not
// trusted (0), or can't be read.
func TestMigrate_ATinyFileCountsTheFilesystemsCluster(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
	const files = 300
	key := putTiny2743(t, client, files, 1) // 1.2 MiB in 4 KiB blocks, 37.5 MiB in 128 KiB clusters
	const free = 4 << 20                    // a limit of 3.6 MiB

	for i, tc := range []struct {
		name    string
		unit    int64
		unitErr error
		fails   bool
	}{
		{name: "an exFAT drive with 128 KiB clusters", unit: 128 << 10, fails: true},
		{name: "NTFS with 64 KiB clusters", unit: 64 << 10, fails: true},
		{name: "4 KiB blocks", unit: 4 << 10},
		{name: "a smaller unit", unit: 512},
		{name: "a unit migrate doesn't trust", unit: 0},
		{name: "a unit that can't be read", unitErr: errors.New("cargoship-test 2761: statfs failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()
			prefix := fmt.Sprintf("migrated-2761-%d-%d", i, time.Now().UnixNano())
			m := NewMigrator(&MigratorConfig{S3Client: client})
			m.freeSpace = func(string) (int64, error) { return free, nil }
			m.inodeStat = func(string) (uint64, uint64, inodeKind, error) { return 1 << 30, 1 << 30, inodesFixed, nil }
			var asked []string
			m.blockSize = func(path string) (int64, error) {
				asked = append(asked, path)
				return tc.unit, tc.unitErr
			}
			res, err := m.Migrate(ctx, &MigrateRequest{
				SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, key),
				Destination:   fmt.Sprintf("s3://%s/%s", migrateBucket, prefix),
				Region:        "us-east-1", TempDir: tempDir, ShardCount: 2,
				SkipValidation: true, Quiet: true,
			})
			if assert.Len(t, asked, 1, "the filesystem's unit wasn't read once") {
				assert.Contains(t, asked[0], tempDir, "the unit was read at %s, not in %s", asked[0], tempDir)
			}
			if !tc.fails {
				require.NoError(t, err)
				require.True(t, res.Success, "errors: %v", res.Errors)
				assert.EqualValues(t, files, res.FilesExtracted)
				return
			}
			require.Error(t, err, "%s migrated with %d bytes free in %d-byte units", key, free, tc.unit)
			assert.ErrorIs(t, err, extraction.ErrMaxBytes)
			for _, want := range []string{key, "90%", tempDir, fmt.Sprintf("%d-byte blocks", tc.unit), "--temp-dir"} {
				assert.Contains(t, err.Error(), want)
			}
			left, rerr := os.ReadDir(tempDir)
			require.NoError(t, rerr)
			assert.Empty(t, left, "the failed extraction left files in the temp dir")
			out, lerr := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(migrateBucket), Prefix: aws.String(prefix + "/")})
			require.NoError(t, lerr)
			assert.Zero(t, aws.ToInt32(out.KeyCount), "the failed migration stored objects")
		})
	}
}

// TestMigrate_AnEmptyEntryCountsAt4KiBWhateverTheUnit pins the #2838
// review, 2. Where no fixed table bounds the inodes (entryLimits), every
// entry an extraction creates counts at least a block, and that block
// followed the filesystem's allocation unit, so on XFS, btrfs or tmpfs
// with 64 KiB blocks each empty file, link and directory counted 64 KiB:
// an archive of many empty files v0.54.0 migrated was refused. The unit is
// a regular file's content's alone now, and an entry counts 4 KiB at
// least, as v0.54.0 counted it. A 1-byte file still counts the unit.
func TestMigrate_AnEmptyEntryCountsAt4KiBWhateverTheUnit(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
	const files = 300
	empty := putTiny2743(t, client, files, 0) // 1.2 MiB in 4 KiB entries, 18.8 MiB in 64 KiB ones
	tiny := putTiny2743(t, client, files, 1)  // 18.8 MiB in 64 KiB blocks
	const free = 4 << 20                      // a limit of 3.6 MiB

	for i, tc := range []struct {
		name, key string
		kind      inodeKind
		fails     bool
	}{
		{name: "empty files where the inodes aren't a fixed table", key: empty, kind: inodesDynamic},
		{name: "empty files where they are", key: empty, kind: inodesFixed},
		{name: "files of a byte where the inodes aren't a fixed table", key: tiny, kind: inodesDynamic, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()
			prefix := fmt.Sprintf("migrated-2838-%d-%d", i, time.Now().UnixNano())
			m := NewMigrator(&MigratorConfig{S3Client: client})
			m.freeSpace = func(string) (int64, error) { return free, nil }
			m.inodeStat = func(string) (uint64, uint64, inodeKind, error) { return 1 << 30, 1 << 30, tc.kind, nil }
			m.blockSize = func(string) (int64, error) { return 64 << 10, nil }
			res, err := m.Migrate(ctx, &MigrateRequest{
				SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, tc.key),
				Destination:   fmt.Sprintf("s3://%s/%s", migrateBucket, prefix),
				Region:        "us-east-1", TempDir: tempDir, ShardCount: 2,
				SkipValidation: true, Quiet: true,
			})
			if tc.fails {
				require.Error(t, err, "%s migrated with %d bytes free in 64 KiB units", tc.key, free)
				assert.ErrorIs(t, err, extraction.ErrMaxBytes)
				assert.Contains(t, err.Error(), fmt.Sprintf("%d-byte blocks", 64<<10))
				return
			}
			require.NoError(t, err, "an archive of %d empty files was refused with %d bytes free", files, free)
			require.True(t, res.Success, "errors: %v", res.Errors)
			assert.EqualValues(t, files, res.FilesExtracted)
		})
	}
}
