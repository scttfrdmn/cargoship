//go:build integration

package migration

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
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

// putTiny2743 stores a .tar.zst of n files of size bytes in data/, and
// returns its key.
func putTiny2743(t *testing.T, client *s3.Client, n int, size int64) string {
	t.Helper()
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf, zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	tw := tar.NewWriter(enc)
	for i := range n {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("data/f%04d.txt", i), Mode: 0o644, Size: size}))
		_, err = tw.Write(bytes.Repeat([]byte{'x'}, int(size)))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, enc.Close())
	key := fmt.Sprintf("legacy/tiny2743-%d.tar.zst", time.Now().UnixNano())
	_, err = client.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(migrateBucket), Key: aws.String(key), Body: bytes.NewReader(buf.Bytes()),
	})
	require.NoError(t, err)
	return key
}

// TestMigrate_AnArchiveOfManyTinyFilesPastTheFreeBlocksOrInodesFails pins
// #2743. migrate bounded an extraction by 90% of the free bytes at its temp
// dir, but counted a file's bytes, not the 4 KiB block it takes, nor the
// inode: an archive of very many tiny files filled the disk, or its inode
// table, inside that limit. migrate now counts the blocks and stops at 90%
// of the free inodes there too, saying why and what to do, and leaves
// nothing in the temp dir or at the destination. A filesystem with no
// fixed number of inodes, or whose count can't be read, isn't limited.
func TestMigrate_AnArchiveOfManyTinyFilesPastTheFreeBlocksOrInodesFails(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
	const files = 300
	key := putTiny2743(t, client, files, 1) // 300 bytes, in 1.2 MiB of blocks

	tests := []struct {
		name     string
		free     int64
		inodes   int64
		fixed    bool
		inodeErr error
		wantErr  error
		says     []string
	}{
		{name: "past the free blocks", free: 1 << 20, inodes: 1 << 30, fixed: true, wantErr: extraction.ErrMaxBytes,
			says: []string{fmt.Sprint(1<<20 - (1<<20)/10), "4096-byte blocks", "--temp-dir"}},
		{name: "past the free inodes", free: 1 << 30, inodes: files, fixed: true, wantErr: extraction.ErrMaxEntries,
			says: []string{fmt.Sprint(files - files/10), "inodes", "--temp-dir"}},
		{name: "within both", free: 4 << 20, inodes: 2 * files, fixed: true},
		{name: "no fixed number of inodes", free: 1 << 30},
		{name: "free inodes that can't be read", free: 1 << 30, inodeErr: errors.New("cargoship-test 2743: statfs failed")},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()
			prefix := fmt.Sprintf("migrated-2743-%d-%d", i, time.Now().UnixNano())
			m := NewMigrator(&MigratorConfig{S3Client: client})
			m.freeSpace = func(string) (int64, error) { return tc.free, nil }
			var asked []string
			m.freeInodes = func(path string) (int64, bool, error) {
				asked = append(asked, path)
				return tc.inodes, tc.fixed, tc.inodeErr
			}
			res, err := m.Migrate(ctx, &MigrateRequest{
				SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, key),
				Destination:   fmt.Sprintf("s3://%s/%s", migrateBucket, prefix),
				Region:        "us-east-1", TempDir: tempDir, ShardCount: 2,
				SkipValidation: true, Quiet: true,
			})
			require.Len(t, asked, 1, "the free inodes weren't read once")
			assert.True(t, strings.HasPrefix(asked[0], tempDir), "the free inodes were read at %s, not in %s", asked[0], tempDir)
			if tc.wantErr == nil {
				require.NoError(t, err)
				require.True(t, res.Success, "errors: %v", res.Errors)
				assert.EqualValues(t, files, res.FilesExtracted)
				return
			}

			require.Error(t, err, "%s migrated with %d bytes and %d inodes free", key, tc.free, tc.inodes)
			assert.ErrorIs(t, err, tc.wantErr)
			for _, want := range append([]string{key, "90%", tempDir}, tc.says...) {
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

// TestMigrate_EmptyFilesWithNoFixedInodesStopAtTheByteLimit pins the #2757
// review. On a filesystem with no fixed number of inodes (btrfs, NTFS),
// migrate sets no entry limit, and an empty file counted nothing against
// the byte limit in blocks. So an archive of millions of empty files, a
// few KiB of zstd, extracted unbounded until their metadata filled the
// disk. Each counts a block there now, so it stops at the byte limit. With
// free inodes to bound them, the same archive extracts.
func TestMigrate_EmptyFilesWithNoFixedInodesStopAtTheByteLimit(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
	const files = 300
	key := putTiny2743(t, client, files, 0) // no bytes, in 300 entries
	const free = 1 << 20

	for i, fixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("a fixed number of inodes %v", fixed), func(t *testing.T) {
			tempDir := t.TempDir()
			prefix := fmt.Sprintf("migrated-2757-%d-%d", i, time.Now().UnixNano())
			m := NewMigrator(&MigratorConfig{S3Client: client})
			m.freeSpace = func(string) (int64, error) { return free, nil }
			m.freeInodes = func(string) (int64, bool, error) {
				if fixed {
					return 1 << 20, true, nil
				}
				return 0, false, nil
			}
			res, err := m.Migrate(ctx, &MigrateRequest{
				SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, key),
				Destination:   fmt.Sprintf("s3://%s/%s", migrateBucket, prefix),
				Region:        "us-east-1", TempDir: tempDir, ShardCount: 2,
				SkipValidation: true, Quiet: true,
			})
			if fixed {
				require.NoError(t, err)
				require.True(t, res.Success, "errors: %v", res.Errors)
				assert.EqualValues(t, files, res.FilesExtracted)
				return
			}
			require.Error(t, err, "%d empty files migrated unbounded on a filesystem with no fixed inodes", files)
			assert.ErrorIs(t, err, extraction.ErrMaxBytes)
			for _, want := range []string{key, fmt.Sprint(free - free/10), "4096-byte blocks", "--temp-dir"} {
				assert.Contains(t, err.Error(), want)
			}
			left, rerr := os.ReadDir(tempDir)
			require.NoError(t, rerr)
			assert.Empty(t, left, "the failed extraction left files in the temp dir")
		})
	}
}
