//go:build integration

package cmd

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// balanceUpload uploads n files of size random bytes over shards shards in
// class, always chunked, and returns the upload's prefix and ID. 300 files of
// 16 KiB over 8 shards is one chunk, of which a rebalance moves part and
// keeps the chunk; 2 files over 4 shards is one chunk it vacates.
func balanceUpload(t *testing.T, e *uploadEmulator, name string, n, size, shards int, class string) (prefix, id string) {
	t.Helper()
	src := t.TempDir()
	for i := range n {
		buf := make([]byte, size)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%03d.dat", i)), buf, 0o600))
	}
	_, err := e.upload(t, src, name, "--direct-upload=false", "--shard-count", fmt.Sprint(shards), "--storage-class", class)
	require.NoError(t, err)
	return name, uploadIDFromKeys(t, name, e.keys(t, name))
}

// balance runs `cargoship balance s3://bucket/prefix/uploads/id ARGS...` with
// in as its standard input, and returns what it printed. A nil in is an empty
// file: no terminal to ask on.
func (e *uploadEmulator) balance(t *testing.T, prefix, id string, in io.Reader, args ...string) (string, error) {
	t.Helper()
	if in == nil {
		in = fileInput(t, "")
	}
	var out bytes.Buffer
	c := NewBalanceCmd()
	c.SetArgs(append([]string{"s3://" + e.bucket + "/" + prefix + "/uploads/" + id, "--region", testRegion}, args...))
	c.SetIn(in)
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage, c.SilenceErrors = true, true
	err := c.Execute()
	return out.String(), err
}

// fileInput returns a regular file holding text: a standard input that is not
// a terminal, so balance can't ask on it. (A strings.Reader stands for a
// terminal: isInteractive reads anything but a file as one.)
func fileInput(t *testing.T, text string) *os.File {
	t.Helper()
	p := filepath.Join(t.TempDir(), "answer")
	require.NoError(t, os.WriteFile(p, []byte(text), 0o600))
	f, err := os.Open(p)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// putChunk stores a tar.zst chunk at key in class, holding a file of size
// random bytes at each of paths.
func (e *uploadEmulator) putChunk(t *testing.T, key string, class types.StorageClass, paths []string, size int) {
	t.Helper()
	var body bytes.Buffer
	zw, err := zstd.NewWriter(&body)
	require.NoError(t, err)
	tw := tar.NewWriter(zw)
	for _, p := range paths {
		data := make([]byte, size)
		_, err := rand.Read(data)
		require.NoError(t, err)
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: p, Mode: 0o600, Size: int64(size), Typeflag: tar.TypeReg}))
		_, err = tw.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		Body: bytes.NewReader(body.Bytes()), StorageClass: class})
	require.NoError(t, err)
}

// classOf returns key's storage class as HeadObject reports it, an absent
// class read as STANDARD.
func (e *uploadEmulator) classOf(t *testing.T, key string) types.StorageClass {
	t.Helper()
	out, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err)
	if out.StorageClass == "" {
		return types.StorageClassStandard
	}
	return out.StorageClass
}

// rebalanceChunks returns the keys under prefix a rebalance wrote.
func rebalanceChunks(keys []string) []string {
	var got []string
	for _, k := range keys {
		if strings.Contains(k, "/chunk-rebalance-") {
			got = append(got, k)
		}
	}
	return got
}

// TestBalanceExecute_KeepsTheSourceStorageClass pins #1531 (a): balance
// --execute wrote every new chunk as STANDARD whatever class the upload was
// in, so rebalancing a STANDARD_IA or GLACIER_IR upload moved its data to
// STANDARD, billed at STANDARD's price.
func TestBalanceExecute_KeepsTheSourceStorageClass(t *testing.T) {
	for _, class := range []types.StorageClass{types.StorageClassStandardIa, types.StorageClassGlacierIr} {
		t.Run(string(class), func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix, id := balanceUpload(t, e, "keep", 300, 16*1024, 8, string(class))

			out, err := e.balance(t, prefix, id, nil, "--execute")
			require.NoError(t, err, out)

			written := rebalanceChunks(e.keys(t, prefix))
			require.NotEmpty(t, written, "the rebalance must write a chunk: %s", out)
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			for _, c := range m.Chunks {
				key := manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key)
				assert.Equal(t, class, e.classOf(t, key), "chunk %s", key)
			}
		})
	}
}

// TestBalanceExecute_RefusesArchivedSourceChunks pins #1531 (b): a GLACIER or
// DEEP_ARCHIVE chunk can't be read until it is restored, and balance read it
// with GetObject, which failed partway with InvalidObjectState. It is now
// refused before anything is written, saying to restore first.
func TestBalanceExecute_RefusesArchivedSourceChunks(t *testing.T) {
	for _, class := range []types.StorageClass{types.StorageClassGlacier, types.StorageClassDeepArchive} {
		t.Run(string(class), func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix, id := balanceUpload(t, e, "archived", 300, 16*1024, 8, string(class))
			before := e.keys(t, prefix)

			out, err := e.balance(t, prefix, id, nil, "--execute")
			require.Error(t, err, out)
			assert.Contains(t, err.Error(), "restore")
			assert.Contains(t, err.Error(), string(class))
			assert.Equal(t, before, e.keys(t, prefix), "nothing may be written or deleted")

			out, err = e.balance(t, prefix, id, nil, "--dry-run")
			require.NoError(t, err, out)
			assert.Contains(t, out, "--execute would refuse")
		})
	}
}

// TestBalanceExecute_RefusesMixedStorageClasses pins #1531 (c): source chunks
// in more than one class (an --auto-tier upload) are refused, since a new
// chunk mixes files from several old ones. They were all rewritten as
// STANDARD.
func TestBalanceExecute_RefusesMixedStorageClasses(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	// The upload command makes one chunk of a tree this small, so the upload
	// is built here: shard 0 holds a STANDARD chunk and a STANDARD_IA one of
	// ten equal files each, and shards 1 to 3 are empty. A rebalance moves
	// three quarters of shard 0, so it reads both chunks.
	const prefix, id = "mixed", "20261204-mixed"
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: e.bucket, Prefix: prefix,
		CompressionType: "zstd", ShardCount: 4, TotalFiles: 20, TotalChunks: 2,
		Shards: []manifest.ShardEntry{{ID: 0, ChunkCount: 2, FileCount: 20, UncompressedSize: 20 * 1024}, {ID: 1}, {ID: 2}, {ID: 3}}}
	for c, class := range []types.StorageClass{types.StorageClassStandard, types.StorageClassStandardIa} {
		rel := fmt.Sprintf("uploads/%s/shard-0/chunk-%d.tar.zst", id, c)
		var paths []string
		for i := range 10 {
			paths = append(paths, fmt.Sprintf("c%d/f%02d.dat", c, i))
		}
		e.putChunk(t, prefix+"/"+rel, class, paths, 1024)
		m.Chunks = append(m.Chunks, manifest.ChunkEntry{ID: c, ShardID: 0, S3Key: rel, FileCount: 10, FilePaths: paths, UncompressedSize: 10 * 1024})
		m.Shards[0].ChunkKeys = append(m.Shards[0].ChunkKeys, rel)
		for _, p := range paths {
			m.Files = append(m.Files, manifest.FileEntry{Path: p, Size: 1024, ShardID: 0, ChunkID: c, S3Key: rel, ObjectETag: "e", Mode: new(uint32(0o644))})
		}
	}
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))

	plan, err := pipeline.RebalanceShards(ctx, m, &pipeline.RebalanceConfig{ImbalanceThreshold: 2.0, DryRun: true})
	require.NoError(t, err)
	require.NotNil(t, plan.Plan, "the upload must be imbalanced")
	sources := map[int]bool{}
	for _, mv := range plan.Plan.Moves {
		sources[mv.SourceChunk] = true
	}
	require.Len(t, sources, 2, "the rebalance must read both chunks")
	before := e.keys(t, prefix)

	out, err := e.balance(t, prefix, id, nil, "--execute")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "more than one storage class")
	assert.Equal(t, before, e.keys(t, prefix), "nothing may be written or deleted")
}

// TestBalanceDryRun_WarnsOfEarlyDeletionCharges pins #1531 (d): the chunks a
// rebalance vacates are deleted, and a STANDARD_IA chunk deleted before 30
// days is billed for the rest of them. The dry run says so, and which class
// the new chunks get.
func TestBalanceDryRun_WarnsOfEarlyDeletionCharges(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, "early", 2, 16*1024, 4, "STANDARD_IA")
	before := e.keys(t, prefix)

	out, err := e.balance(t, prefix, id, nil, "--dry-run")
	require.NoError(t, err, out)
	assert.Contains(t, out, "STANDARD_IA")
	assert.Contains(t, out, "30-day minimum storage duration")
	assert.Contains(t, out, "early deletion")
	assert.Equal(t, before, e.keys(t, prefix), "a dry run writes nothing")
}

// TestBalanceExecute_ConfirmsEarlyDeletionCharges pins #1531 (d) for
// --execute: deleting a young STANDARD_IA chunk is billed for the rest of its
// 30 days, so balance asks first, and with no terminal to ask on it refuses.
func TestBalanceExecute_ConfirmsEarlyDeletionCharges(t *testing.T) {
	t.Run("declined", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix, id := balanceUpload(t, e, "declined", 2, 16*1024, 4, "STANDARD_IA")
		before := e.keys(t, prefix)

		out, err := e.balance(t, prefix, id, strings.NewReader("n\n"), "--execute")
		require.Error(t, err, out)
		assert.Contains(t, out, "early deletion")
		assert.Contains(t, err.Error(), "cancelled")
		assert.Equal(t, before, e.keys(t, prefix), "nothing may be written or deleted")
	})
	t.Run("no terminal", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix, id := balanceUpload(t, e, "noterm", 2, 16*1024, 4, "STANDARD_IA")
		before := e.keys(t, prefix)

		out, err := e.balance(t, prefix, id, fileInput(t, "y\n"), "--execute")
		require.Error(t, err, out)
		assert.ErrorIs(t, err, ErrUsage)
		assert.Contains(t, err.Error(), "--yes")
		assert.Equal(t, before, e.keys(t, prefix), "nothing may be written or deleted")
	})
	for name, run := range map[string]func(e *uploadEmulator, prefix, id string) (string, error){
		"accepted": func(e *uploadEmulator, prefix, id string) (string, error) {
			return e.balance(t, prefix, id, strings.NewReader("y\n"), "--execute")
		},
		"--yes": func(e *uploadEmulator, prefix, id string) (string, error) {
			return e.balance(t, prefix, id, nil, "--execute", "--yes")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix, id := balanceUpload(t, e, "accepted", 2, 16*1024, 4, "STANDARD_IA")
			before := e.keys(t, prefix)

			out, err := run(e, prefix, id)
			require.NoError(t, err, out)
			assert.Contains(t, out, "early deletion")
			written := rebalanceChunks(e.keys(t, prefix))
			require.NotEmpty(t, written, out)
			for _, key := range written {
				assert.Equal(t, types.StorageClassStandardIa, e.classOf(t, key), "chunk %s", key)
			}
			for _, key := range before {
				if strings.Contains(key, "/chunk-") {
					assert.NotContains(t, e.keys(t, prefix), key, "the vacated chunk is deleted")
				}
			}
		})
	}
}
