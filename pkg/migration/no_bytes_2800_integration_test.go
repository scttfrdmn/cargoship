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

// TestMigrate_NoFreeBytesIsRefusedBeforeExtracting pins #2800. With no
// bytes free at the temp dir, the byte limit, 90% of them and at least 1,
// since 0 is none, was 1, so the extraction began: an empty file counts no
// bytes, and extracted until the filesystem refused one with a raw ENOSPC
// part-way. migrate now refuses before it extracts, with the byte limit's
// error, the temp dir and what to do. The free space is faked, so here the
// filesystem has room for the archive's empty files, which migrated.
// Below 0, as FreeBSD reports f_bavail once root has used its reserve, is
// none free too. Free space that can't be read refuses nothing, as before
// (TestMigrate_AnArchiveDecodingPastTheFreeSpaceFails).
func TestMigrate_NoFreeBytesIsRefusedBeforeExtracting(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })

	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf, zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	tw := tar.NewWriter(enc)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "data/", Mode: 0o755, Typeflag: tar.TypeDir}))
	for _, name := range []string{"data/empty-1.txt", "data/empty-2.txt"} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: 0}))
	}
	require.NoError(t, tw.Close())
	require.NoError(t, enc.Close())
	key := fmt.Sprintf("legacy/nobytes2800-%d.tar.zst", time.Now().UnixNano())
	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(migrateBucket), Key: aws.String(key), Body: bytes.NewReader(buf.Bytes()),
	})
	require.NoError(t, err)

	for _, free := range []int64{0, -4096} {
		t.Run(fmt.Sprint(free), func(t *testing.T) {
			tempDir := t.TempDir()
			prefix := fmt.Sprintf("migrated-2800-%d", time.Now().UnixNano())
			m := NewMigrator(&MigratorConfig{S3Client: client})
			// The #2800 review, finding 2: the temp dir was made before the
			// free space was read, so on a full disk the mkdir failed with a
			// raw ENOSPC first. It is read at the dir the temp dir is made
			// in, before anything is made there, and refused then.
			var reads []string
			m.freeSpace = func(path string) (int64, error) {
				made, rerr := os.ReadDir(tempDir)
				require.NoError(t, rerr)
				assert.Empty(t, made, "the free space was read once a temp dir was made in %s", tempDir)
				reads = append(reads, path)
				return free, nil
			}
			_, err := m.Migrate(ctx, &MigrateRequest{
				SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, key),
				Destination:   fmt.Sprintf("s3://%s/%s", migrateBucket, prefix),
				Region:        "us-east-1", TempDir: tempDir, ShardCount: 2,
				SkipValidation: true, Quiet: true,
			})
			require.Error(t, err, "%s migrated with %d bytes free", key, free)
			assert.Equal(t, []string{tempDir}, reads, "refused at the read before the temp dir is made")
			assert.ErrorIs(t, err, extraction.ErrMaxBytes)
			for _, want := range []string{key, tempDir, "no bytes are free", "--temp-dir"} {
				assert.Contains(t, err.Error(), want)
			}
			left, rerr := os.ReadDir(tempDir)
			require.NoError(t, rerr)
			assert.Empty(t, left, "the refused extraction left its temp dir")
			out, lerr := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(migrateBucket),
				Prefix: aws.String(prefix + "/")})
			require.NoError(t, lerr)
			assert.Zero(t, aws.ToInt32(out.KeyCount), "the refused migration stored objects")
		})
	}

	// A little free space still extracts what fits: the archive's directory
	// and empty files, which the byte limit counts in 4 KiB blocks (#2757),
	// so 1 MiB of it, not a byte.
	m := NewMigrator(&MigratorConfig{S3Client: client})
	m.freeSpace = func(string) (int64, error) { return 1 << 20, nil }
	res, err := m.Migrate(ctx, &MigrateRequest{
		SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, key),
		Destination:   fmt.Sprintf("s3://%s/migrated-2800-one-%d", migrateBucket, time.Now().UnixNano()),
		Region:        "us-east-1", TempDir: t.TempDir(), ShardCount: 2,
		SkipValidation: true, Quiet: true,
	})
	require.NoError(t, err, "%s wasn't migrated with 1 MiB free", key)
	require.True(t, res.Success, "errors: %v", res.Errors)
	assert.EqualValues(t, 2, res.FilesExtracted)
}
