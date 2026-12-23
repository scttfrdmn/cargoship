//go:build integration

package migration

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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

// zeros2736 reads as zero bytes, without end.
type zeros2736 struct{}

func (zeros2736) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// putBomb2736 stores a .tar.zst of a small file and a file of size zero
// bytes, which zstd compresses to a few KiB, and returns its key.
func putBomb2736(t *testing.T, client *s3.Client, size int64) string {
	t.Helper()
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf, zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	tw := tar.NewWriter(enc)
	small := []byte("cargoship-test 2736 small file\n")
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "data/small.txt", Mode: 0o644, Size: int64(len(small))}))
	_, err = tw.Write(small)
	require.NoError(t, err)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "data/zeros.bin", Mode: 0o644, Size: size}))
	_, err = io.CopyN(tw, zeros2736{}, size)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, enc.Close())
	key := fmt.Sprintf("legacy/bomb2736-%d.tar.zst", time.Now().UnixNano())
	_, err = client.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(migrateBucket), Key: aws.String(key), Body: bytes.NewReader(buf.Bytes()),
	})
	require.NoError(t, err)
	t.Logf("%s is %d bytes, and decodes to more than %d", key, buf.Len(), size)
	return key
}

// putHeaders2736 stores a .tar.zst of a small file and n entries of one
// directory, n 512-byte headers that extract nothing more, and returns its
// key.
func putHeaders2736(t *testing.T, client *s3.Client, n int) string {
	t.Helper()
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf, zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	tw := tar.NewWriter(enc)
	small := []byte("cargoship-test 2744 small file\n")
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "data/small.txt", Mode: 0o644, Size: int64(len(small))}))
	_, err = tw.Write(small)
	require.NoError(t, err)
	for range n {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: "data/", Mode: 0o755, Typeflag: tar.TypeDir}))
	}
	require.NoError(t, tw.Close())
	require.NoError(t, enc.Close())
	key := fmt.Sprintf("legacy/headers2744-%d.tar.zst", time.Now().UnixNano())
	_, err = client.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(migrateBucket), Key: aws.String(key), Body: bytes.NewReader(buf.Bytes()),
	})
	require.NoError(t, err)
	return key
}

// TestMigrate_AnArchiveDecodingPastTheFreeSpaceFails pins #2736. migrate
// extracts a user's archive to its temp dir, and nothing bounded what it
// wrote there: a few KiB of zstd that decoded to far more filled the disk.
// migrate now limits the extraction to 90% of the free space at its temp
// dir. Past that, it fails, saying why and what to do, and leaves nothing
// in the temp dir or at the destination. When the free space can't be
// read, it extracts unbounded, as it did.
func TestMigrate_AnArchiveDecodingPastTheFreeSpaceFails(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion("us-east-1"))
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
	const size = 16 << 20
	bomb := putBomb2736(t, client, size)
	headers := putHeaders2736(t, client, 8192) // 4 MiB of headers

	tests := []struct {
		name    string
		key     string
		free    int64
		freeErr error
		wantErr error
		says    string
	}{
		{name: "more than the free space", key: bomb, free: 8 << 20, wantErr: extraction.ErrMaxBytes, says: "--temp-dir"},
		{name: "more than 90% of it", key: bomb, free: size + size/20, wantErr: extraction.ErrMaxBytes, says: "--temp-dir"},
		{name: "within it", key: bomb, free: 2 * size},
		{name: "free space that can't be read", key: bomb, freeErr: errors.New("cargoship-test 2736: statfs failed")},
		// #2744 review: a stream of headers past the decode limit is no
		// reason to free space, and the error doesn't say it is.
		{name: "headers past the decode limit", key: headers, free: 1 << 20, wantErr: extraction.ErrDecodeLimit,
			says: "tar -tvf"},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()
			prefix := fmt.Sprintf("migrated-2736-%d-%d", i, time.Now().UnixNano())
			m := NewMigrator(&MigratorConfig{S3Client: client})
			var asked []string
			m.blockSize = func(string) (int64, error) { return 4 << 10, nil } // #2761: whatever the host's filesystem
			m.freeSpace = func(path string) (int64, error) {
				asked = append(asked, path)
				return tc.free, tc.freeErr
			}
			res, err := m.Migrate(ctx, &MigrateRequest{
				SourceArchive: fmt.Sprintf("s3://%s/%s", migrateBucket, tc.key),
				Destination:   fmt.Sprintf("s3://%s/%s", migrateBucket, prefix),
				Region:        "us-east-1", TempDir: tempDir, ShardCount: 2,
				SkipValidation: true, Quiet: true,
			})
			defer func() {
				assert.NotEmpty(t, asked, "the free space wasn't read")
				for _, p := range asked {
					assert.True(t, strings.HasPrefix(p, tempDir), "the free space was read at %s, not in %s", p, tempDir)
				}
			}()
			if tc.wantErr == nil {
				require.NoError(t, err)
				require.True(t, res.Success, "errors: %v", res.Errors)
				assert.EqualValues(t, 2, res.FilesExtracted)
				return
			}

			require.Error(t, err, "%s migrated with %d bytes free", tc.key, tc.free)
			assert.ErrorIs(t, err, tc.wantErr)
			for _, want := range []string{tc.key, fmt.Sprint(tc.free - tc.free/10), "90%", tempDir, tc.says} {
				assert.Contains(t, err.Error(), want)
			}
			// #2744 review: the limits count bytes, not filesystem blocks or
			// inodes (#2743), so the error doesn't promise the disk can't fill.
			assert.NotContains(t, err.Error(), "can't fill")
			left, rerr := os.ReadDir(tempDir)
			require.NoError(t, rerr)
			assert.Empty(t, left, "the failed extraction left files in the temp dir")
			out, lerr := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(migrateBucket), Prefix: aws.String(prefix + "/")})
			require.NoError(t, lerr)
			assert.Zero(t, aws.ToInt32(out.KeyCount), "the failed migration stored objects")
		})
	}
}
