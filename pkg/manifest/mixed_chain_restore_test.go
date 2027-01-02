package manifest

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mixedStore serves objects by key and honors a byte Range with a 206
// Content-Range, as S3 does.
type mixedStore map[string][]byte

func (s mixedStore) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	data, ok := s[*in.Key]
	if !ok {
		return nil, fmt.Errorf("NoSuchKey: %s", *in.Key)
	}
	if in.Range == nil {
		return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(data))}, nil
	}
	var start, end int64
	if _, err := fmt.Sscanf(*in.Range, "bytes=%d-%d", &start, &end); err != nil {
		return nil, err
	}
	cr := fmt.Sprintf("bytes %d-%d/%d", start, end, len(data))
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(data[start : end+1])), ContentRange: &cr}, nil
}

// mixedChainManifest is the merged view of a chain whose base packed its files
// into chunks (one framed, one plain) and whose delta stored its files
// directly, under prefix "mixed", as MergeChain produces it. It returns the
// manifest, a store holding every object, and the content of every file.
func mixedChainManifest(t *testing.T) (*Manifest, mixedStore, map[string][]byte) {
	t.Helper()
	want := map[string][]byte{}
	store := mixedStore{}

	// A framed chunk: restored by ranged GETs of one frame.
	framed := []framedFile{
		{"base/a.txt", bytes.Repeat([]byte("cargoship-mixed-a-"), 1500)},
		{"base/b.txt", bytes.Repeat([]byte("cargoship-mixed-b-"), 1500)},
	}
	const framedKey = "uploads/base/shard-0/chunk-0.tar.zst"
	obj, frames, offsets := buildStdlibFramedChunk(t, framed, 16*1024)
	m := framedManifest(framedKey, framed, frames, offsets)
	m.Prefix = "mixed"
	m.UploadID = "delta"
	m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
	m.Chunks[0].CompressedSize = int64(len(obj))
	store["mixed/"+framedKey] = obj
	for i, f := range framed {
		m.Files[i].Checksum = sha256hex(f.content)
		want[f.name] = f.content
	}

	// A plain chunk: restored by downloading and walking the whole tar.
	plain := []framedFile{{"base/c.txt", []byte("cargoship-mixed-c: packed in a plain chunk\n")}}
	const plainKey = "uploads/base/shard-1/chunk-0.tar.zst"
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	for _, f := range plain {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.content))}))
		_, err := tw.Write(f.content)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	var zbuf bytes.Buffer
	enc, err := zstd.NewWriter(&zbuf)
	require.NoError(t, err)
	_, err = enc.Write(tarBuf.Bytes())
	require.NoError(t, err)
	require.NoError(t, enc.Close())
	store["mixed/"+plainKey] = zbuf.Bytes()
	m.Chunks = append(m.Chunks, ChunkEntry{
		ID: 0, ShardID: 1, S3Key: plainKey, FileCount: len(plain), CompressedSize: int64(zbuf.Len()),
		Checksum: sha256hex(zbuf.Bytes()), CreatedAt: time.Now(), UploadedAt: time.Now(),
	})
	for _, f := range plain {
		m.Files = append(m.Files, FileEntry{Path: f.name, Size: int64(len(f.content)), ModTime: time.Now(),
			ShardID: 1, S3Key: plainKey, Checksum: sha256hex(f.content), ObjectETag: "e", Mode: new(uint32(0o644))})
		want[f.name] = f.content
	}

	// The delta's direct objects: each object is the file's raw bytes. One of
	// them is itself a zstd-compressed tar, which must be restored as is, not
	// unpacked.
	direct := []framedFile{
		{"delta/d.txt", []byte("cargoship-mixed-d: stored directly by the delta\n")},
		{"delta/e.tar.zst", zbuf.Bytes()},
	}
	for _, f := range direct {
		key := "mixed/uploads/delta/files/" + f.name
		store[key] = f.content
		m.Files = append(m.Files, FileEntry{Path: f.name, Size: int64(len(f.content)), ModTime: time.Now(),
			S3Key: key, Checksum: sha256hex(f.content), ObjectETag: "e", Mode: new(uint32(0o644))})
		want[f.name] = f.content
	}
	m.TotalChunks = len(m.Chunks)
	m.TotalFiles = int64(len(m.Files))
	return m, store, want
}

// TestBatchRestore_MixedChain is #1106: in a manifest with both chunks and
// direct objects, each file is restored the way it was stored. Deciding once
// per manifest opened every direct object as a tar chunk.
func TestBatchRestore_MixedChain(t *testing.T) {
	m, store, want := mixedChainManifest(t)
	targets := make([]string, 0, len(want))
	for name := range want {
		targets = append(targets, name)
	}

	for _, verify := range []bool{true, false} {
		t.Run(fmt.Sprintf("verify=%v", verify), func(t *testing.T) {
			dest := t.TempDir()
			stats, err := NewSelectiveExtractor(m, store, 0).SetVerify(verify).BatchRestore(restoreCtx(t), targets, dest)
			require.NoError(t, err)
			assert.Equal(t, int64(0), stats.Failed, "errors: %v", stats.Errors)
			assert.Equal(t, int64(len(want)), stats.Restored)
			for name, content := range want {
				got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(name)))
				require.NoError(t, err, name)
				assert.Equal(t, content, got, "%s must restore byte-identical", name)
			}
		})
	}
}

// TestDeepVerify_MixedChain: verify --deep already routes per file (#724);
// it must keep agreeing with restore on the mixed layout.
func TestDeepVerify_MixedChain(t *testing.T) {
	m, store, want := mixedChainManifest(t)
	dv := NewDeepVerifier(m, store)
	chunks, err := dv.VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.True(t, chunks.Passed(), "chunks: %+v", chunks.Chunks)
	files, err := dv.VerifyFiles(context.Background())
	require.NoError(t, err)
	assert.True(t, files.Passed(), "files: %+v", files.Files)
	assert.Equal(t, len(want), files.OK)
}
