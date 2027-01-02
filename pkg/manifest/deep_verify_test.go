package manifest

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeDownloader serves object bytes from an in-memory map and can simulate
// missing objects. It implements manifest.S3Downloader.
type fakeDownloader struct {
	objects map[string][]byte
}

func (f *fakeDownloader) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	key := *in.Key
	data, ok := f.objects[key]
	if !ok {
		return nil, fmt.Errorf("NoSuchKey: %s", key)
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(data))}, nil
}

func sha256hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// manifestWith builds a minimal manifest with the given chunks and algorithm.
func manifestWith(algo string, chunks []ChunkEntry) *Manifest {
	return &Manifest{
		Version:           ManifestVersion,
		Bucket:            "test-bucket",
		ChecksumAlgorithm: algo,
		Chunks:            chunks,
	}
}

// TestDeepVerify_AllOK verifies a clean pass when every object matches.
func TestDeepVerify_AllOK(t *testing.T) {
	c0 := []byte("chunk-zero-contents")
	c1 := []byte("chunk-one-different-contents")
	dl := &fakeDownloader{objects: map[string][]byte{
		"uploads/u/shard-0/chunk-0.tar.zst": c0,
		"uploads/u/shard-0/chunk-1.tar.zst": c1,
	}}
	m := manifestWith(ChecksumAlgorithmSHA256, []ChunkEntry{
		{ID: 0, S3Key: "uploads/u/shard-0/chunk-0.tar.zst", Checksum: sha256hex(c0)},
		{ID: 1, S3Key: "uploads/u/shard-0/chunk-1.tar.zst", Checksum: sha256hex(c1)},
	})

	res, err := NewDeepVerifier(m, dl).VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.True(t, res.Passed())
	assert.Equal(t, 2, res.OK)
	assert.Equal(t, 0, res.Mismatched)
	assert.Equal(t, int64(len(c0)), res.Chunks[0].SizeGot)
}

// TestDeepVerify_DetectsCorruption is the trust-defining test: a stored object
// whose bytes were altered must be flagged as a mismatch and fail the verify.
func TestDeepVerify_DetectsCorruption(t *testing.T) {
	original := []byte("the original archive bytes")
	corrupted := []byte("the CORRUPTED archive bytes")
	dl := &fakeDownloader{objects: map[string][]byte{
		"uploads/u/shard-0/chunk-0.tar.zst": corrupted, // stored bytes differ
	}}
	m := manifestWith(ChecksumAlgorithmSHA256, []ChunkEntry{
		{ID: 0, S3Key: "uploads/u/shard-0/chunk-0.tar.zst", Checksum: sha256hex(original)},
	})

	res, err := NewDeepVerifier(m, dl).VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.False(t, res.Passed(), "corruption must fail verification")
	assert.Equal(t, 1, res.Mismatched)
	assert.Equal(t, ChunkVerifyMismatch, res.Chunks[0].Status)
	assert.Equal(t, sha256hex(original), res.Chunks[0].Expected)
	assert.Equal(t, sha256hex(corrupted), res.Chunks[0].Actual)
}

// TestDeepVerify_MissingObject flags an object that isn't in S3.
func TestDeepVerify_MissingObject(t *testing.T) {
	dl := &fakeDownloader{objects: map[string][]byte{}} // nothing stored
	m := manifestWith(ChecksumAlgorithmSHA256, []ChunkEntry{
		{ID: 0, S3Key: "uploads/u/shard-0/chunk-0.tar.zst", Checksum: sha256hex([]byte("x"))},
	})

	res, err := NewDeepVerifier(m, dl).VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.False(t, res.Passed())
	assert.Equal(t, 1, res.Missing)
	assert.Equal(t, ChunkVerifyMissing, res.Chunks[0].Status)
	assert.Contains(t, res.Chunks[0].Err, "NoSuchKey")
}

// TestDeepVerify_UnverifiableNoChecksum fails when a chunk has no recorded
// checksum even though the algorithm is set.
func TestDeepVerify_UnverifiableNoChecksum(t *testing.T) {
	c0 := []byte("data")
	dl := &fakeDownloader{objects: map[string][]byte{"k0": c0}}
	m := manifestWith(ChecksumAlgorithmSHA256, []ChunkEntry{
		{ID: 0, S3Key: "k0", Checksum: ""}, // no checksum recorded
	})

	res, err := NewDeepVerifier(m, dl).VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.False(t, res.Passed(), "unverifiable must fail in deep mode")
	assert.Equal(t, 1, res.Unverifiable)
	assert.Equal(t, ChunkVerifyUnverifiable, res.Chunks[0].Status)
}

// TestDeepVerify_PreCaptureManifest fails cleanly when the manifest predates
// checksum capture (no algorithm) — every chunk is unverifiable, not a false pass.
func TestDeepVerify_PreCaptureManifest(t *testing.T) {
	dl := &fakeDownloader{objects: map[string][]byte{"k0": []byte("x")}}
	m := manifestWith("", []ChunkEntry{
		{ID: 0, S3Key: "k0", Checksum: "deadbeef"}, // checksum present but no algorithm
	})

	res, err := NewDeepVerifier(m, dl).VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.False(t, res.Passed())
	assert.Equal(t, 1, res.Unverifiable)
}

// TestDeepVerify_UnknownAlgorithm_Unverifiable is the CSH-SEC-005 verify-side
// regression: a manifest declaring a checksum algorithm this build cannot
// recompute must report chunks Unverifiable (not a pass), even when they carry a
// checksum — closing the fail-open where an unrecognized algorithm silently
// skipped verification.
func TestDeepVerify_UnknownAlgorithm_Unverifiable(t *testing.T) {
	content := []byte("x")
	dl := &fakeDownloader{objects: map[string][]byte{"k0": content}}
	m := manifestWith("md5-not-supported", []ChunkEntry{
		{ID: 0, S3Key: "k0", Checksum: sha256hex(content)}, // even a correct sha256 must not pass
	})

	res, err := NewDeepVerifier(m, dl).VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.False(t, res.Passed(), "unknown algorithm must not report a pass")
	assert.Equal(t, 1, res.Unverifiable)
	assert.Equal(t, 0, res.OK)
}

// TestDeepVerify_MixedContinuesPastFailure verifies the walk reports every chunk
// rather than stopping at the first failure.
func TestDeepVerify_MixedContinuesPastFailure(t *testing.T) {
	good := []byte("good")
	dl := &fakeDownloader{objects: map[string][]byte{
		"k0": good,
		"k1": []byte("corrupted"),
		// k2 missing
	}}
	m := manifestWith(ChecksumAlgorithmSHA256, []ChunkEntry{
		{ID: 0, S3Key: "k0", Checksum: sha256hex(good)},
		{ID: 1, S3Key: "k1", Checksum: sha256hex([]byte("expected"))},
		{ID: 2, S3Key: "k2", Checksum: sha256hex([]byte("z"))},
	})

	res, err := NewDeepVerifier(m, dl).VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 3, res.TotalChunks)
	assert.Equal(t, 1, res.OK)
	assert.Equal(t, 1, res.Mismatched)
	assert.Equal(t, 1, res.Missing)
	assert.Len(t, res.Chunks, 3, "reports all chunks")
}

// TestResolveObjectKey covers the three S3Key shapes deep verify must handle.
func TestResolveObjectKey(t *testing.T) {
	tests := []struct {
		name           string
		prefix, bucket string
		s3Key          string
		want           string
	}{
		{"relative key with prefix", "myprefix", "b", "uploads/u/shard-0/chunk-0.tar.zst", "myprefix/uploads/u/shard-0/chunk-0.tar.zst"},
		{"relative key no prefix", "", "b", "uploads/u/shard-0/chunk-0.tar.zst", "uploads/u/shard-0/chunk-0.tar.zst"},
		{"already prefixed", "myprefix", "b", "myprefix/uploads/u/chunk-0", "myprefix/uploads/u/chunk-0"},
		{"bucket-qualified", "myprefix", "b", "b/myprefix/uploads/u/chunk-0", "myprefix/uploads/u/chunk-0"},
		{"full URL", "myprefix", "cargoship-test", "http://127.0.0.1:9000/cargoship-test/myprefix/uploads/u/chunk-0", "myprefix/uploads/u/chunk-0"},
		{"https URL no prefix", "", "b", "https://s3.amazonaws.com/b/uploads/u/chunk-0", "uploads/u/chunk-0"},
		// S3 permits ':' in object keys, so a "://" that isn't in scheme
		// position is part of the key and must survive. Previously the whole
		// key collapsed to the bare prefix. Found by FuzzResolveObjectKey.
		{"colon-slash-slash inside key", "pfx", "b", "pfx/uploads/u/weird://name.txt", "pfx/uploads/u/weird://name.txt"},
		{"empty scheme is not a URL", "pfx", "b", "://nohost", "pfx/://nohost"},
		// Slashes around a prefix are not significant, but "pfx//key" is a
		// different S3 object than "pfx/key". Found by FuzzResolveObjectKey.
		{"trailing slash on prefix", "pfx/", "b", "uploads/u/chunk-0", "pfx/uploads/u/chunk-0"},
		{"leading slash on key", "pfx", "b", "/uploads/u/chunk-0", "pfx/uploads/u/chunk-0"},
		// A resolved key whose first segment equals the bucket name must not have
		// that segment eaten on a second resolve pass. Found by FuzzResolveObjectKey.
		{"prefix-scoped key shadowing bucket name", "b/x", "b", "b/x/chunk-0", "b/x/chunk-0"},
		{"URL with a leading slash", "pfx", "b", "/http://host/b/pfx/uploads/u/c-0", "pfx/uploads/u/c-0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ResolveObjectKey(tt.prefix, tt.bucket, tt.s3Key))
		})
	}
}

// TestDeepVerify_ResolvesURLKeys verifies the verifier fetches the right object
// when S3Key was stored as a full URL (as some upload managers return).
func TestDeepVerify_ResolvesURLKeys(t *testing.T) {
	c0 := []byte("archive-contents")
	dl := &fakeDownloader{objects: map[string][]byte{
		"pfx/uploads/u/shard-0/chunk-0.tar.zst": c0, // stored under the resolved key
	}}
	m := &Manifest{
		Version: ManifestVersion, Bucket: "bkt", Prefix: "pfx",
		ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks: []ChunkEntry{{
			ID:       0,
			S3Key:    "http://host:9000/bkt/pfx/uploads/u/shard-0/chunk-0.tar.zst",
			Checksum: sha256hex(c0),
		}},
	}
	res, err := NewDeepVerifier(m, dl).VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.True(t, res.Passed(), "should resolve the URL key and verify OK")
}

// TestDeepVerify_EmptyManifestNotPass ensures a manifest with zero chunks is not
// reported as a pass (nothing was actually verified).
func TestDeepVerify_EmptyManifestNotPass(t *testing.T) {
	m := manifestWith(ChecksumAlgorithmSHA256, nil)
	res, err := NewDeepVerifier(m, &fakeDownloader{}).VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.False(t, res.Passed())
	assert.Equal(t, 0, res.TotalChunks)
}

// makeTarZst builds a zstd-compressed tar containing the given name->content
// entries, for file-level deep-verify tests.
func makeTarZst(t *testing.T, entries map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	require.NoError(t, err)
	tw := tar.NewWriter(zw)
	for name, content := range entries {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(content))}))
		_, err := tw.Write(content)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// TestVerifyFiles_AllOK verifies per-file checksums match after extraction.
func TestVerifyFiles_AllOK(t *testing.T) {
	fileA := []byte("contents of file a")
	fileB := []byte("contents of file b, longer")
	chunk := makeTarZst(t, map[string][]byte{"a.txt": fileA, "b.txt": fileB})

	dl := &fakeDownloader{objects: map[string][]byte{"pfx/chunk-0": chunk}}
	m := &Manifest{
		Version: ManifestVersion, Bucket: "bkt", Prefix: "pfx",
		CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks: []ChunkEntry{{ID: 0, S3Key: "chunk-0"}},
		Files: []FileEntry{
			{Path: "a.txt", ChunkID: 0, S3Key: "chunk-0", Size: int64(len(fileA)), Checksum: sha256hex(fileA)},
			{Path: "b.txt", ChunkID: 0, S3Key: "chunk-0", Size: int64(len(fileB)), Checksum: sha256hex(fileB)},
		},
	}

	res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
	require.NoError(t, err)
	assert.True(t, res.Passed(), "%+v", res)
	assert.Equal(t, 2, res.OK)
	assert.Equal(t, 2, res.TotalFiles)
}

// TestVerifyFiles_DetectsCorruptedFile flags a file whose content changed even
// if the surrounding chunk is otherwise readable.
func TestVerifyFiles_DetectsCorruptedFile(t *testing.T) {
	good := []byte("the real content")
	tampered := []byte("the fake content") // same length, so the hash is what fails
	// Chunk actually stores the tampered bytes; manifest records the good hash.
	chunk := makeTarZst(t, map[string][]byte{"a.txt": tampered})

	dl := &fakeDownloader{objects: map[string][]byte{"pfx/chunk-0": chunk}}
	m := &Manifest{
		Version: ManifestVersion, Bucket: "bkt", Prefix: "pfx",
		CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks: []ChunkEntry{{ID: 0, S3Key: "chunk-0"}},
		Files:  []FileEntry{{Path: "a.txt", ChunkID: 0, S3Key: "chunk-0", Size: int64(len(good)), Checksum: sha256hex(good)}},
	}

	res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
	require.NoError(t, err)
	assert.False(t, res.Passed())
	assert.Equal(t, 1, res.Mismatched)
	assert.Equal(t, ChunkVerifyMismatch, res.Files[0].Status)
}

// TestVerifyFiles_MissingFromChunk flags a manifest file absent from the tar.
func TestVerifyFiles_MissingFromChunk(t *testing.T) {
	fileA := []byte("only a is present")
	chunk := makeTarZst(t, map[string][]byte{"a.txt": fileA})

	dl := &fakeDownloader{objects: map[string][]byte{"pfx/chunk-0": chunk}}
	m := &Manifest{
		Version: ManifestVersion, Bucket: "bkt", Prefix: "pfx",
		CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks: []ChunkEntry{{ID: 0, S3Key: "chunk-0"}},
		Files: []FileEntry{
			{Path: "a.txt", ChunkID: 0, S3Key: "chunk-0", Size: int64(len(fileA)), Checksum: sha256hex(fileA)},
			{Path: "b.txt", ChunkID: 0, S3Key: "chunk-0", Checksum: sha256hex([]byte("missing"))},
		},
	}

	res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
	require.NoError(t, err)
	assert.False(t, res.Passed())
	assert.Equal(t, 1, res.OK)
	assert.Equal(t, 1, res.Missing)
}

// TestVerifyFiles_Unverifiable flags a file with no recorded checksum.
func TestVerifyFiles_Unverifiable(t *testing.T) {
	fileA := []byte("content")
	chunk := makeTarZst(t, map[string][]byte{"a.txt": fileA})

	dl := &fakeDownloader{objects: map[string][]byte{"pfx/chunk-0": chunk}}
	m := &Manifest{
		Version: ManifestVersion, Bucket: "bkt", Prefix: "pfx",
		CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks: []ChunkEntry{{ID: 0, S3Key: "chunk-0"}},
		Files:  []FileEntry{{Path: "a.txt", ChunkID: 0, S3Key: "chunk-0", Size: int64(len(fileA)), Checksum: ""}}, // no checksum
	}

	res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
	require.NoError(t, err)
	assert.False(t, res.Passed())
	assert.Equal(t, 1, res.Unverifiable)
}

// TestVerifyFiles_VerifiesDuplicatesThroughOriginal: a deduplicated file has
// no stored bytes of its own, so it is proven through the chunk member holding
// its content rather than skipped (#970).
func TestVerifyFiles_VerifiesDuplicatesThroughOriginal(t *testing.T) {
	fileA := []byte("original")
	chunk := makeTarZst(t, map[string][]byte{"a.txt": fileA})
	dl := &fakeDownloader{objects: map[string][]byte{"pfx/chunk-0": chunk}}
	m := &Manifest{
		Version: ManifestVersion, Bucket: "bkt", Prefix: "pfx",
		CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks: []ChunkEntry{{ID: 0, S3Key: "chunk-0"}},
		Files: []FileEntry{
			{Path: "a.txt", ChunkID: 0, S3Key: "chunk-0", Size: int64(len(fileA)), Checksum: sha256hex(fileA)},
			{Path: "dup.txt", ChunkID: 0, S3Key: "chunk-0", IsDuplicate: true, Checksum: sha256hex(fileA), Mode: new(uint32(0o644))},
		},
	}
	res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, res.TotalFiles, "the duplicate is counted")
	assert.Equal(t, 2, res.OK)
	assert.True(t, res.Passed())
}

// TestVerifyFiles_MergedChainCollidingIdents is the #554 regression: a
// chain-merged manifest (#552) unions chunks from multiple uploads that reuse
// (ShardID, ID) = (0, 0) with DISTINCT S3Keys. Resolving files→chunk by the
// composite ident would send both files to the first (0,0) chunk and mis-verify
// one; the S3Key join routes each file to the chunk that actually holds it.
func TestVerifyFiles_MergedChainCollidingIdents(t *testing.T) {
	fileA := []byte("file a lives in upload one")
	fileB := []byte("file b lives in upload two")
	chunkU1 := makeTarZst(t, map[string][]byte{"a.txt": fileA})
	chunkU2 := makeTarZst(t, map[string][]byte{"b.txt": fileB})
	dl := &fakeDownloader{objects: map[string][]byte{
		"pfx/u1/shard-0/chunk-0": chunkU1,
		"pfx/u2/shard-0/chunk-0": chunkU2,
	}}
	m := &Manifest{
		Version: ManifestVersion, Bucket: "bkt", Prefix: "pfx",
		CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		// Both chunks reuse (ShardID 0, ID 0) — the merged-chain shape.
		Chunks: []ChunkEntry{
			{ID: 0, ShardID: 0, S3Key: "u1/shard-0/chunk-0"},
			{ID: 0, ShardID: 0, S3Key: "u2/shard-0/chunk-0"},
		},
		Files: []FileEntry{
			{Path: "a.txt", ChunkID: 0, ShardID: 0, S3Key: "u1/shard-0/chunk-0", Size: int64(len(fileA)), Checksum: sha256hex(fileA)},
			{Path: "b.txt", ChunkID: 0, ShardID: 0, S3Key: "u2/shard-0/chunk-0", Size: int64(len(fileB)), Checksum: sha256hex(fileB)},
		},
	}
	res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
	require.NoError(t, err)
	assert.True(t, res.Passed(), "both files must verify against their own chunk (%+v)", res)
	assert.Equal(t, 2, res.OK)
	assert.Zero(t, res.Missing)
	assert.Zero(t, res.Mismatched)
}

// TestTarNameToFileKey covers whole-file and split-part name parsing. Only a
// name that is exactly "<path>.part<digits>" has the split-part shape (#980):
// Sscanf's numeric-prefix match read "x.part1.rar" as part 1 of "x".
func TestTarNameToFileKey(t *testing.T) {
	cases := []struct {
		name   string
		path   string
		part   int
		isPart bool
	}{
		{"dir/file.bin", "dir/file.bin", 0, false},
		{"dir/big.bin.part3", "dir/big.bin", 3, true},
		{"dir/big.bin.part0", "dir/big.bin", 0, true},
		{"dir/big.bin.part12", "dir/big.bin", 12, true},
		{"x.part1.part2", "x.part1", 2, true},
		{"x.part1.rar", "x.part1.rar", 0, false},
		{"x.part01.zip", "x.part01.zip", 0, false},
		{"x.part1rar", "x.part1rar", 0, false},
		{"x.part", "x.part", 0, false},
		{"x.part-1", "x.part-1", 0, false},
		{"x.part+1", "x.part+1", 0, false},
		{"x.part 1", "x.part 1", 0, false},
		{"x.part1 ", "x.part1 ", 0, false},
		{"x.part99999999999999999999", "x.part99999999999999999999", 0, false},
		{".part1", ".part1", 0, false},
		{"dir/x.partial", "dir/x.partial", 0, false},
	}
	for _, tc := range cases {
		path, part, isPart := tarNameToFileKey(tc.name)
		assert.Equal(t, tc.path, path, tc.name)
		assert.Equal(t, tc.part, part, tc.name)
		assert.Equal(t, tc.isPart, isPart, tc.name)
	}
}

// TestMemberEntry covers the manifest-aware member lookup (#980), including a
// chunk that holds both a whole file named "v.part1" and part 1 of a split
// file "v", where only the archiver's PAX record tells the members apart.
func TestMemberEntry(t *testing.T) {
	const key = "chunk-0"
	wholeV := &FileEntry{Path: "v.part1", S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}
	partV := &FileEntry{Path: "v", S3Key: key, PartIndex: 1, TotalParts: 2, ObjectETag: "e", Mode: new(uint32(0o644))}
	unsplit := &FileEntry{Path: "w", S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}
	expected := map[entryKey]*FileEntry{
		entryKeyOf(wholeV):  wholeV,
		entryKeyOf(partV):   partV,
		entryKeyOf(unsplit): unsplit,
	}
	pax := map[string]string{paxPartIndex: "1"}

	cases := []struct {
		name string
		hdr  tar.Header
		key  string
		want *FileEntry
	}{
		{"both readings, no PAX record: the whole file", tar.Header{Name: "v.part1"}, key, wholeV},
		{"both readings, PAX record: the split part", tar.Header{Name: "v.part1", PAXRecords: pax}, key, partV},
		{"part shape, entry not split", tar.Header{Name: "w.part0"}, key, nil},
		{"whole file", tar.Header{Name: "w"}, key, unsplit},
		{"another chunk's entry", tar.Header{Name: "w"}, "chunk-1", nil},
		{"unknown name", tar.Header{Name: "nope"}, key, nil},
	}
	for _, tc := range cases {
		k, got, ok := memberEntry(tc.key, &tc.hdr, expected)
		assert.Equal(t, tc.want != nil, ok, tc.name)
		assert.Same(t, tc.want, got, tc.name)
		if tc.want != nil {
			assert.Equal(t, entryKeyOf(tc.want), k, tc.name)
		}
	}
}

// TestVerifyFiles_PartLikeNames is the #980 regression through VerifyFiles: a
// whole file whose name merely looks like a split part verifies as itself, and
// a real split part is matched only to an entry the manifest records as split.
func TestVerifyFiles_PartLikeNames(t *testing.T) {
	type member struct {
		name    string
		content []byte
	}
	whole := func(path string, c []byte) FileEntry {
		return FileEntry{Path: path, S3Key: "chunk-0", Size: int64(len(c)), Checksum: sha256hex(c)}
	}
	part := func(path string, idx, total int, c []byte) FileEntry {
		f := whole(path, c)
		f.PartIndex, f.TotalParts, f.Length, f.Size = idx, total, int64(len(c)), 10*int64(len(c))
		return f
	}
	rar1 := []byte("cargoship-980 volume one of a multi-volume rar")
	rar2 := []byte("cargoship-980 volume two")
	zip1 := []byte("cargoship-980 zip volume")
	exact := []byte("cargoship-980 a whole file named like a part")
	p0 := []byte("cargoship-980 part zero of a split file")
	p1 := []byte("cargoship-980 part one")

	cases := []struct {
		name    string
		members []member
		files   []FileEntry
		ok      int
		missing int
	}{
		{
			name:    "multi-volume archive names are whole files",
			members: []member{{"data/x.part1.rar", rar1}, {"data/x.part2.rar", rar2}, {"data/y.part01.zip", zip1}},
			files:   []FileEntry{whole("data/x.part1.rar", rar1), whole("data/x.part2.rar", rar2), whole("data/y.part01.zip", zip1)},
			ok:      3,
		},
		{
			name:    "a whole file named exactly like a part is not a split part",
			members: []member{{"data/notes.part2", exact}},
			files:   []FileEntry{whole("data/notes.part2", exact)},
			ok:      1,
		},
		{
			name:    "a split file's parts match its split entries",
			members: []member{{"data/big.bin.part0", p0}, {"data/big.bin.part1", p1}},
			files:   []FileEntry{part("data/big.bin", 0, 2, p0), part("data/big.bin", 1, 2, p1)},
			ok:      2,
		},
		{
			name:    "a part-shaped member does not stand in for an unsplit entry",
			members: []member{{"data/z.part0", p1}},
			files:   []FileEntry{whole("data/z", p1)},
			missing: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entries := make(map[string][]byte, len(tc.members))
			for _, m := range tc.members {
				entries[m.name] = m.content
			}
			chunk := makeTarZst(t, entries)
			m := &Manifest{
				Version: ManifestVersion, Bucket: "bkt", Prefix: "pfx",
				CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
				Chunks: []ChunkEntry{{ID: 0, S3Key: "chunk-0", Checksum: sha256hex(chunk)}},
				Files:  tc.files,
			}
			dl := &fakeDownloader{objects: map[string][]byte{"pfx/chunk-0": chunk}}
			res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
			require.NoError(t, err)
			assert.Equal(t, tc.ok, res.OK, "%+v", res.Files)
			assert.Equal(t, tc.missing, res.Missing, "%+v", res.Files)
			assert.Zero(t, res.Mismatched, "%+v", res.Files)
			assert.Len(t, res.Files, len(tc.files))
			assert.Equal(t, tc.missing == 0, res.Passed())
		})
	}
}

// TestVerifyFiles_ChainKeepsSupersededCopy is the #1033 regression. A sync chain
// retains the base chunk (it still holds an unchanged file), and that chunk also
// holds the OLD copy of a file a later version modified. The merged manifest
// points the modified file at the new chunk, so the old copy is not part of the
// dataset and must not be checked against the new entry.
func TestVerifyFiles_ChainKeepsSupersededCopy(t *testing.T) {
	kept := []byte("cargoship-1033-kept: unchanged since the base version")
	oldA := []byte("cargoship-1033-a: the base version's copy")
	newA := []byte("cargoship-1033-a: the modified copy, a different length")
	base := makeTarZst(t, map[string][]byte{"a.txt": oldA, "kept.txt": kept})
	head := makeTarZst(t, map[string][]byte{"a.txt": newA})

	merged := func() *Manifest {
		return &Manifest{
			Version: ManifestVersion, Bucket: "bkt", Prefix: "pfx",
			CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
			Chunks: []ChunkEntry{
				{ID: 0, S3Key: "uploads/base/shard-0/chunk-0.tar.zst", Checksum: sha256hex(base)},
				{ID: 0, S3Key: "uploads/head/shard-0/chunk-0.tar.zst", Checksum: sha256hex(head)},
			},
			Files: []FileEntry{
				{Path: "a.txt", S3Key: "uploads/head/shard-0/chunk-0.tar.zst", Size: int64(len(newA)), Checksum: sha256hex(newA)},
				{Path: "kept.txt", S3Key: "uploads/base/shard-0/chunk-0.tar.zst", Size: int64(len(kept)), Checksum: sha256hex(kept)},
			},
		}
	}

	t.Run("healthy chain passes", func(t *testing.T) {
		dl := &fakeDownloader{objects: map[string][]byte{
			"pfx/uploads/base/shard-0/chunk-0.tar.zst": base,
			"pfx/uploads/head/shard-0/chunk-0.tar.zst": head,
		}}
		res, err := NewDeepVerifier(merged(), dl).VerifyFiles(context.Background())
		require.NoError(t, err)
		assert.True(t, res.Passed(), "a healthy chain must pass: %+v", res)
		assert.Equal(t, 2, res.TotalFiles)
		assert.Equal(t, 2, res.OK, "each file is counted once, from the object its entry names")
		assert.Zero(t, res.Mismatched)
		assert.Len(t, res.Files, 2)
	})

	t.Run("the superseded copy does not stand in for a missing head", func(t *testing.T) {
		dl := &fakeDownloader{objects: map[string][]byte{
			"pfx/uploads/base/shard-0/chunk-0.tar.zst": base,
		}}
		res, err := NewDeepVerifier(merged(), dl).VerifyFiles(context.Background())
		require.NoError(t, err)
		assert.False(t, res.Passed())
		assert.Equal(t, 1, res.OK, "kept.txt")
		assert.Equal(t, 1, res.Missing, "a.txt's object is gone")
		assert.Zero(t, res.Mismatched)
		assert.Len(t, res.Files, 2)
	})

	// A --enable-dedup duplicate recorded by the base version restores from the
	// base chunk's member, even after that member's own path was modified. It is
	// still proven by that member's bytes.
	t.Run("a base duplicate of the superseded copy still verifies", func(t *testing.T) {
		m := merged()
		m.Files = append(m.Files, FileEntry{
			Path: "dup-of-old-a.txt", S3Key: "uploads/base/shard-0/chunk-0.tar.zst",
			Size: int64(len(oldA)), IsDuplicate: true, Checksum: sha256hex(oldA), Mode: new(uint32(0o644)),
		})
		dl := &fakeDownloader{objects: map[string][]byte{
			"pfx/uploads/base/shard-0/chunk-0.tar.zst": base,
			"pfx/uploads/head/shard-0/chunk-0.tar.zst": head,
		}}
		res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
		require.NoError(t, err)
		assert.True(t, res.Passed(), "%+v", res)
		assert.Equal(t, 3, res.OK)
	})
}
