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

	// The inodes are statfs's f_files and f_ffree, and what its type says
	// of them, which entryLimits judges.
	tests := []struct {
		name         string
		free         int64
		total, inode uint64
		kind         inodeKind
		inodeErr     error
		wantErr      error
		says         []string
	}{
		{name: "past the free blocks", free: 1 << 20, total: 1 << 30, inode: 1 << 30, kind: inodesFixed,
			wantErr: extraction.ErrMaxBytes, says: []string{fmt.Sprint(1<<20 - (1<<20)/10), "4096-byte blocks", "--temp-dir"}},
		{name: "past the free inodes", free: 1 << 30, total: 4 * files, inode: files, kind: inodesFixed,
			wantErr: extraction.ErrMaxEntries, says: []string{fmt.Sprint(files - files/10), "inodes", "--temp-dir"}},
		// #2757 review, round 3: a type migrate doesn't know is bounded by
		// its free inodes too.
		{name: "past the free inodes of an unknown type", free: 1 << 30, total: 4 * files, inode: files,
			wantErr: extraction.ErrMaxEntries, says: []string{fmt.Sprint(files - files/10), "inodes", "--temp-dir"}},
		{name: "within both", free: 4 << 20, total: 4 * files, inode: 2 * files, kind: inodesFixed},
		{name: "no fixed number of inodes", free: 1 << 30},
		{name: "free inodes that can't be read", free: 1 << 30, inodeErr: errors.New("cargoship-test 2743: statfs failed")},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()
			prefix := fmt.Sprintf("migrated-2743-%d-%d", i, time.Now().UnixNano())
			m := NewMigrator(&MigratorConfig{S3Client: client})
			m.blockSize = func(string) (int64, error) { return 4 << 10, nil } // #2761: whatever the host's filesystem
			m.freeSpace = func(string) (int64, error) { return tc.free, nil }
			var asked []string
			m.inodeStat = func(path string) (uint64, uint64, inodeKind, error) {
				asked = append(asked, path)
				return tc.total, tc.inode, tc.kind, tc.inodeErr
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

			require.Error(t, err, "%s migrated with %d bytes and %d inodes free", key, tc.free, tc.inode)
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
// free inodes to bound them, as ext4's table does, the same archive
// extracts. Round 2: APFS, ZFS and XFS report a count of inodes that grows
// with the free space, which was taken as a fixed table, so the entry limit
// was in the billions and empty files were unbounded there. Round 3: XFS
// caps its count at maxicount, which the counts can't tell from ext4's
// table, so the filesystem's type says, and one of a type migrate doesn't
// know counts each entry a block too. The inodes are statfs's f_files and
// f_ffree, APFS's at its ratio of one free inode for each 102.4 bytes free.
func TestMigrate_EmptyFilesWithNoFixedInodesStopAtTheByteLimit(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
	const files = 300
	key := putTiny2743(t, client, files, 0) // no bytes, in 300 entries
	const free = 1 << 20

	for i, tc := range []struct {
		name         string
		total, inode uint64
		kind         inodeKind
		fixed        bool
	}{
		{name: "btrfs", kind: inodesDynamic},
		{name: "apfs", total: free*10/1024 + 64, inode: free * 10 / 1024, kind: inodesDynamic},
		// #2757 review, round 3: XFS caps f_files at maxicount, which can
		// report fewer free inodes than ext4 at its densest.
		{name: "xfs, its inodes capped", total: 4096, inode: 1500, kind: inodesDynamic},
		{name: "an unknown type", total: 4096, inode: 2000},
		{name: "ext4", total: 4096, inode: 2000, kind: inodesFixed, fixed: true},
	} {
		fixed := tc.fixed
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()
			prefix := fmt.Sprintf("migrated-2757-%d-%d", i, time.Now().UnixNano())
			m := NewMigrator(&MigratorConfig{S3Client: client})
			m.blockSize = func(string) (int64, error) { return 4 << 10, nil } // #2761: whatever the host's filesystem
			m.freeSpace = func(string) (int64, error) { return free, nil }
			m.inodeStat = func(string) (uint64, uint64, inodeKind, error) { return tc.total, tc.inode, tc.kind, nil }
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
			require.Error(t, err, "%d empty files migrated unbounded on %s, which has no fixed inodes", files, tc.name)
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
