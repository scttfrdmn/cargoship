package manifest

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// streamTestPrefix starts the generated test content, so it never begins with
// some format's magic number.
const streamTestPrefix = "cargoship-restore-stream-test\n"

// streamContent returns a reader of n deterministic, incompressible bytes.
func streamContent(n int64) io.Reader {
	rng := rand.New(rand.NewChaCha8([32]byte{'c', 's', 'h'}))
	return io.LimitReader(io.MultiReader(bytes.NewReader([]byte(streamTestPrefix)), rngReader{rng}), n)
}

type rngReader struct{ r *rand.Rand }

func (g rngReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(g.r.Uint32())
	}
	return len(p), nil
}

// sizedObject serves one object from memory, reporting its ContentLength as S3
// does, without copying it per request.
type sizedObject struct {
	key  string
	data []byte
}

func (o *sizedObject) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if *in.Key != o.key {
		return nil, &notFoundErr{key: *in.Key}
	}
	n := int64(len(o.data))
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(o.data)), ContentLength: &n}, nil
}

type notFoundErr struct{ key string }

func (e *notFoundErr) Error() string { return "NoSuchKey: " + e.key }

// largeFileChunk builds a chunk holding one size-byte file, plain or zstd.
func largeFileChunk(t *testing.T, name string, size int64, compress bool) []byte {
	t.Helper()
	var obj bytes.Buffer
	w := io.Writer(&obj)
	var zw *zstd.Encoder
	if compress {
		var err error
		zw, err = zstd.NewWriter(&obj, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
		require.NoError(t, err)
		w = zw
	}
	tw := tar.NewWriter(w)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: size, Typeflag: tar.TypeReg}))
	_, err := io.Copy(tw, streamContent(size))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	if zw != nil {
		require.NoError(t, zw.Close())
	}
	return obj.Bytes()
}

// TestBatchRestore_LargeFileMemoryBounded pins #1034: restore read the whole
// chunk into memory, then the whole file again to hash it, so one 400 MiB file
// took 1.37 GB to restore and a file that uploaded fine could not be restored
// on an ordinary host. The chunk and the file now stream through the decoder
// and hasher to disk, so what a restore allocates no longer grows with the file.
func TestBatchRestore_LargeFileMemoryBounded(t *testing.T) {
	const size = 96 << 20 // well over maxBufferedObject, so the body streams
	h := sha256.New()
	_, err := io.Copy(h, streamContent(size))
	require.NoError(t, err)
	sum := hex.EncodeToString(h.Sum(nil))

	for _, tc := range []struct {
		name     string
		key      string
		compress bool
	}{
		{"plain tar", "shard-0/chunk-0.tar", false},
		{"zstd", "shard-0/chunk-0.tar.zst", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const path = "/src/big/file.bin"
			obj := largeFileChunk(t, path, size, tc.compress)
			m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd",
				ChecksumAlgorithm: ChecksumAlgorithmSHA256, SourcePath: "/src",
				Chunks: []ChunkEntry{{ID: 0, S3Key: tc.key, CompressedSize: int64(len(obj)), Checksum: "unchecked"}},
				Files:  []FileEntry{{Path: path, Size: size, S3Key: tc.key, Checksum: sum, ObjectETag: "e", Mode: new(uint32(0o644))}}}
			se := NewSelectiveExtractor(m, &sizedObject{key: tc.key, data: obj}, 0)
			dest := t.TempDir()

			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			stats, err := se.BatchRestore(restoreCtx(t), []string{path}, dest)
			runtime.ReadMemStats(&after)
			require.NoError(t, err)
			require.Zero(t, stats.Failed, "%v", stats.Errors)
			require.Equal(t, int64(1), stats.Restored)

			allocated := after.TotalAlloc - before.TotalAlloc
			t.Logf("restoring a %d MiB file allocated %d KiB", size>>20, allocated>>10)
			assert.Less(t, allocated, uint64(size/4),
				"restoring a %d MiB file allocated %d MiB: the chunk or the file was held in memory", size>>20, allocated>>20)

			f, err := os.Open(filepath.Join(dest, "big", "file.bin"))
			require.NoError(t, err)
			defer func() { _ = f.Close() }()
			got := sha256.New()
			_, err = io.Copy(got, f)
			require.NoError(t, err)
			assert.Equal(t, sum, hex.EncodeToString(got.Sum(nil)), "the restored file must match")
		})
	}
}

// TestBatchRestore_StreamedChunkFailsLoudly: a streamed chunk that is cut
// short, or larger than the manifest declares, fails its file and leaves
// nothing behind, as the buffered path does (#905, CSH-SEC-003).
func TestBatchRestore_StreamedChunkFailsLoudly(t *testing.T) {
	const size = maxBufferedObject + 1<<20
	const path = "/src/big.bin"
	const key = "chunk-0.tar"
	obj := largeFileChunk(t, path, size, false)
	newManifest := func(declared int64) *Manifest {
		return &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
			Chunks: []ChunkEntry{{ID: 0, S3Key: key, CompressedSize: declared, Checksum: "unchecked"}},
			Files:  []FileEntry{{Path: path, Size: size, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}}}
	}
	for _, tc := range []struct {
		name     string
		declared int64
		stored   io.Reader
		reason   string
	}{
		{"cut short", int64(len(obj)), bytes.NewReader(obj[:len(obj)-1<<19]), "truncated"},
		{"over the declared size", int64(len(obj)) - 2<<20, bytes.NewReader(obj), "safety limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			se := NewSelectiveExtractor(newManifest(tc.declared), &unsizedReader{r: tc.stored}, 0)
			dest := t.TempDir()
			stats, err := se.BatchRestore(restoreCtx(t), []string{path}, dest)
			require.NoError(t, err)
			assert.Zero(t, stats.Restored)
			assert.Equal(t, int64(1), stats.Failed)
			assert.True(t, hasReason(stats, tc.reason), "reasons: %v", stats.Errors)
			_, statErr := os.Stat(filepath.Join(dest, "big.bin"))
			assert.True(t, os.IsNotExist(statErr), "no file may be left behind")
			noTempFiles(t, dest)
		})
	}
}

// unsizedReader serves a body without a ContentLength, so only the streamed
// read's own bounds can catch a bad object.
type unsizedReader struct{ r io.Reader }

func (u *unsizedReader) GetObject(_ context.Context, _ *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return &s3.GetObjectOutput{Body: io.NopCloser(u.r)}, nil
}
