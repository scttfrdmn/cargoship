//go:build integration

package pipeline

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/version"
	"github.com/scttfrdmn/cargoship/internal/zstdlimit"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestUpload_AChunkPaddedPastItsFilesIsntBounded pins the #2716 review,
// round 3. A chunk entry's UncompressedSize is the file bytes archived
// (setArchivedBytes), and archive padding (EnableArchivePadding) is written
// after them, up to MaxPaddingRatio of the archive. The decode bound allows
// twice the file bytes and 8 MiB (#2701), so the decode of an intact chunk
// padded past about half its archive failed at its padding. The padding
// follows the files, so a file with its own checksum was restored by then,
// but one with none (sync --no-file-checksums) waits for the chunk's
// checksum, at the end of the decode, and failed. Such a chunk records no
// writer now (chunkWriter), and isn't bounded, as before v0.55.0; its files
// restore, and verify --deep passes. A chunk with no padding still records
// this release, and is bounded.
func TestUpload_AChunkPaddedPastItsFilesIsntBounded(t *testing.T) {
	for _, tc := range []struct {
		name              string
		padded, checksums bool
	}{
		{"padded, no per-file checksums", true, false},
		{"padded", true, true},
		{"not padded", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, bucket, region := skipped1766(t, nil)
			src := t.TempDir()
			big := make([]byte, 40<<20)
			_, err := rand.Read(big)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(src, "big.bin"), big, 0o600))
			for i := range 3 {
				small := make([]byte, 1<<20)
				_, err := rand.Read(small)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("small-%d.bin", i)), small, 0o600))
			}
			prefix := fmt.Sprintf("padded-2716-%v-%v-%d", tc.padded, tc.checksums, os.Getpid())
			result := upload1766(t, client, bucket, region, prefix, src, func(cfg *PipelineConfig) {
				cfg.EnableCompressedAwareChunking = true
				cfg.EnableArchivePadding = tc.padded
				cfg.MaxPaddingRatio = 0.95
				cfg.FileChecksums = tc.checksums
				cfg.ShardCount = 2
				// Unframed: a restore and a verify --deep then decode the chunk's
				// whole stream, its padding included, where a framed chunk's
				// frames of padding no file needs aren't read.
				cfg.FrameSize = 0
			}, nil, nil)
			m, err := manifest.DownloadFromS3(context.Background(), client, bucket, prefix, result.UploadID)
			require.NoError(t, err)

			var padded int
			for _, c := range m.Chunks {
				pad, files := paddingOf2716(t, client, bucket, manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key))
				t.Logf("chunk %s: %d file bytes recorded, %d archived, %d bytes of padding, written by %q",
					c.S3Key, c.UncompressedSize, files, pad, c.WrittenBy)
				if pad > 0 {
					padded++
					assert.Empty(t, c.WrittenBy, "a padded chunk records no writer, so it isn't bounded")
					continue
				}
				assert.Equal(t, version.Version, c.WrittenBy, "a chunk with no padding is bounded")
			}
			if tc.padded {
				require.NotZero(t, padded, "the test needs a padded chunk")
				var past bool
				for _, c := range m.Chunks {
					pad, _ := paddingOf2716(t, client, bucket, manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key))
					past = past || pad > 2*c.UncompressedSize+decodeArchiveOverhead2716
				}
				require.True(t, past, "the test needs a chunk padded past what a bound allows")
			} else {
				require.Zero(t, padded)
			}
			restoreAll1766(t, client, bucket, prefix, m)
		})
	}
}

// decodeArchiveOverhead2716 is pkg/manifest's decodeArchiveOverhead, the
// slack the decode bound gives a chunk's archive (#2701).
const decodeArchiveOverhead2716 = 8 << 20

// paddingOf2716 reads the chunk at key, decoded as its extension says, and
// returns the size of its archive padding member (.padding), 0 when it has
// none, and its other members'.
func paddingOf2716(t *testing.T, client *s3.Client, bucket, key string) (pad, files int64) {
	t.Helper()
	out, err := client.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	require.NoError(t, err)
	defer func() { _ = out.Body.Close() }()
	var r io.Reader = out.Body
	if manifest.ChunkCompression(key, "zstd") == "zstd" {
		dec, err := zstdlimit.NewReader(out.Body)
		require.NoError(t, err)
		defer dec.Close()
		r = dec
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return pad, files
		}
		require.NoError(t, err)
		if h.Name == ".padding" {
			pad += h.Size
		} else {
			files += h.Size
		}
	}
}
