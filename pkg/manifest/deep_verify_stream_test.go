package manifest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math/rand/v2"
	"runtime"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// streamMemberSize is the member the #1034 test verifies: big enough that a
// verifier holding the object stands out from the decoder's working set.
const streamMemberSize = 64 << 20

// writeLargeChunk writes a one-member .tar.zst whose member is size bytes of
// incompressible data after a fixed, non-magic prefix, so the compressed
// object is about as big as the member. The bytes are generated as they are
// written and never held.
func writeLargeChunk(w io.Writer, size int64) (memberSHA string, err error) {
	enc, err := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(1<<20))
	if err != nil {
		return "", err
	}
	tw := tar.NewWriter(enc)
	if err := tw.WriteHeader(&tar.Header{Name: "data/large.bin", Mode: 0o644, Size: size, Typeflag: tar.TypeReg}); err != nil {
		return "", err
	}
	h := sha256.New()
	rng := rand.NewChaCha8([32]byte{'c', 'a', 'r', 'g', 'o', 's', 'h', 'i', 'p', '-', '1', '0', '3', '4'})
	buf := make([]byte, 64<<10)
	copy(buf, "cargoship-1034-large-member ")
	first := true
	for left := size; left > 0; {
		n := int64(len(buf))
		if n > left {
			n = left
		}
		if first {
			_, _ = rng.Read(buf[len("cargoship-1034-large-member "):n])
			first = false
		} else {
			_, _ = rng.Read(buf[:n])
		}
		_, _ = h.Write(buf[:n])
		if _, err := tw.Write(buf[:n]); err != nil {
			return "", err
		}
		left -= n
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// countingHash is an io.Writer that hashes and counts what it's given.
type countingHash struct {
	h interface {
		io.Writer
		Sum([]byte) []byte
	}
	n int64
}

func (c *countingHash) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return c.h.Write(p)
}

// pipeDownloader serves an object by generating it on demand through a pipe,
// so the test holds no copy of it either.
type pipeDownloader struct {
	write func(io.Writer) error
}

func (d *pipeDownloader) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(d.write(pw)) }()
	return &s3.GetObjectOutput{Body: pr}, nil
}

// TestVerifyFiles_StreamsTheChunk is the verify half of #1034: VerifyFiles
// read the whole compressed chunk into memory before decoding it, so a 400 MiB
// file needed ~950 MB to verify. The object now streams through the hash, the
// decoder and the tar walk, so what verify allocates doesn't grow with it.
func TestVerifyFiles_StreamsTheChunk(t *testing.T) {
	// Learn the object's digest and size without holding it.
	whole := &countingHash{h: sha256.New()}
	memberSHA, err := writeLargeChunk(whole, streamMemberSize)
	require.NoError(t, err)
	chunkSHA := hex.EncodeToString(whole.h.Sum(nil))
	require.Greater(t, whole.n, int64(streamMemberSize), "the data must not compress")

	key := "uploads/u/shard-0/chunk-0.tar.zst"
	m := &Manifest{
		Version: ManifestVersion, Bucket: "bkt", CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks: []ChunkEntry{{ID: 0, S3Key: key, Checksum: chunkSHA, CompressedSize: whole.n}},
		Files: []FileEntry{
			{Path: "data/large.bin", S3Key: key, Size: streamMemberSize, ObjectETag: "e", Mode: new(uint32(0o644))}, // no per-file checksum: the #548 norm
		},
	}
	dl := &pipeDownloader{write: func(w io.Writer) error { _, err := writeLargeChunk(w, streamMemberSize); return err }}

	// The generator's own allocations are counted too, so measure them alone
	// first and allow for them.
	genAlloc := totalAlloc(t, func() {
		_, err := writeLargeChunk(io.Discard, streamMemberSize)
		require.NoError(t, err)
	})

	var res *FilesVerifyResult
	alloc := totalAlloc(t, func() {
		res, err = NewDeepVerifier(m, dl).VerifyFiles(context.Background())
	})
	require.NoError(t, err)
	require.True(t, res.Passed(), "%+v", res)
	assert.Equal(t, 1, res.CoveredByChunk, "proven by the chunk digest, computed as it streamed")
	require.Len(t, res.Files, 1)
	assert.Equal(t, memberSHA, res.Files[0].Actual)

	verifyAlloc := int64(alloc) - int64(genAlloc)
	t.Logf("verify allocated %d MiB beyond the generator's %d MiB, for a %d MiB object",
		verifyAlloc>>20, genAlloc>>20, whole.n>>20)
	assert.Less(t, verifyAlloc, int64(streamMemberSize/4),
		"verify must not hold the chunk: it allocated %d MiB for a %d MiB object", verifyAlloc>>20, whole.n>>20)
}

// totalAlloc returns the bytes fn allocated.
func totalAlloc(t *testing.T, fn func()) uint64 {
	t.Helper()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestVerifyFiles_StreamedProofCoversTheWholeObject: the chunk digest is now
// computed as the walk reads the object, so everything after the tar's end
// (the end-of-archive blocks, a codec's trailer, trailing bytes) must still
// be read into it, for each codec, or a healthy chunk would no longer cover
// its files (#1034).
func TestVerifyFiles_StreamedProofCoversTheWholeObject(t *testing.T) {
	member := []byte("cargoship-1034 a member of a streamed chunk")
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "a.txt", Mode: 0o644, Size: int64(len(member)), Typeflag: tar.TypeReg}))
	_, err := tw.Write(member)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	raw.Write(make([]byte, 10240)) // a record-padded tar has more zeros after the end

	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, err = gw.Write(raw.Bytes())
	require.NoError(t, err)
	require.NoError(t, gw.Close())

	cases := []struct {
		name, key string
		object    []byte
	}{
		{"zstd", "chunk-0.tar.zst", makeTarZst(t, map[string][]byte{"a.txt": member})},
		{"gzip", "chunk-0.tar.gz", gz.Bytes()},
		{"none", "chunk-0.tar", raw.Bytes()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := &Manifest{
				Version: ManifestVersion, Bucket: "bkt", CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
				Chunks: []ChunkEntry{{ID: 0, S3Key: tc.key, Checksum: sha256hex(tc.object)}},
				Files:  []FileEntry{{Path: "a.txt", S3Key: tc.key, Size: int64(len(member)), ObjectETag: "e", Mode: new(uint32(0o644))}},
			}
			dl := &fakeDownloader{objects: map[string][]byte{tc.key: tc.object}}
			res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
			require.NoError(t, err)
			assert.True(t, res.Passed(), "%+v", res)
			assert.Equal(t, 1, res.CoveredByChunk, "%+v", res.Files)
		})
	}
}

// TestVerifyFiles_OversizedStreamFails: with no ContentLength to refuse up
// front, a chunk object that streams past its declared size plus slack fails
// the read (CSH-SEC-003) rather than being read without end.
func TestVerifyFiles_OversizedStreamFails(t *testing.T) {
	member := []byte("cargoship-1034 oversized")
	object := makeTarZst(t, map[string][]byte{"a.txt": member})
	object = append(object, make([]byte, objectSizeSlack+1024)...) // trailing junk past the slack
	m := &Manifest{
		Version: ManifestVersion, Bucket: "bkt", CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks: []ChunkEntry{{ID: 0, S3Key: "chunk-0.tar.zst", CompressedSize: 64, Checksum: sha256hex(object)}},
		Files:  []FileEntry{{Path: "a.txt", S3Key: "chunk-0.tar.zst", Size: int64(len(member))}},
	}
	dl := &fakeDownloader{objects: map[string][]byte{"chunk-0.tar.zst": object}}
	res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
	require.NoError(t, err)
	assert.False(t, res.Passed(), "%+v", res)
	require.Len(t, res.Files, 1)
	assert.NotEqual(t, ChunkVerifyCoveredByChunk, res.Files[0].Status)
}

func TestLimitedBody(t *testing.T) {
	b := &limitedBody{r: bytes.NewReader(make([]byte, 10)), max: 8, what: "obj"}
	n, err := io.Copy(io.Discard, b)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "obj exceeds safety limit of 8 bytes")
	assert.LessOrEqual(t, n, int64(9))
	_, err = b.Read(make([]byte, 4))
	require.Error(t, err, "it stays failed")

	ok := &limitedBody{r: bytes.NewReader(make([]byte, 8)), max: 8, what: "obj"}
	n, err = io.Copy(io.Discard, ok)
	require.NoError(t, err)
	assert.Equal(t, int64(8), n)
}
