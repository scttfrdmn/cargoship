package manifest

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// archivedDownloader serves objects like fakeDownloader, except that the keys
// in archived answer GetObject as S3 does for an unrestored GLACIER or
// DEEP_ARCHIVE object: 403 InvalidObjectState.
type archivedDownloader struct {
	fakeDownloader
	archived map[string]types.StorageClass
}

func (d *archivedDownloader) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if class, ok := d.archived[aws.ToString(in.Key)]; ok {
		return nil, &types.InvalidObjectState{
			Message:      aws.String("The operation is not valid for the object's storage class"),
			StorageClass: class,
		}
	}
	return d.fakeDownloader.GetObject(ctx, in, opts...)
}

// TestDeepVerify_ArchivedObjectsAreNotMissing is part of #1046: an archived
// (unrestored) Glacier object is present, so reporting it MISSING announced
// data loss for data that is only cold. It is reported as needing a restore,
// and still fails the verification, which read nothing.
func TestDeepVerify_ArchivedObjectsAreNotMissing(t *testing.T) {
	a := []byte("cargoship-1046 archived chunk member")
	d := []byte("cargoship-1046 archived direct object")
	chunk := makeTarZst(t, map[string][]byte{"a.txt": a})
	m := &Manifest{
		Version: ManifestVersion, Bucket: "bkt", Prefix: "pfx",
		CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Chunks: []ChunkEntry{{ID: 0, S3Key: "uploads/u/shard-0/chunk-0.tar.zst", Checksum: sha256hex(chunk)}},
		Files: []FileEntry{
			{Path: "a.txt", S3Key: "uploads/u/shard-0/chunk-0.tar.zst", Size: int64(len(a)), Checksum: sha256hex(a)},
			{Path: "dup.txt", S3Key: "uploads/u/shard-0/chunk-0.tar.zst", Size: int64(len(a)), IsDuplicate: true, Checksum: sha256hex(a), Mode: new(uint32(0o644))},
			{Path: "d.txt", S3Key: "uploads/u/files/d.txt", Size: int64(len(d)), Checksum: sha256hex(d), ObjectETag: "e", Mode: new(uint32(0o644))},
		},
	}
	dl := &archivedDownloader{
		fakeDownloader: fakeDownloader{objects: map[string][]byte{}},
		archived: map[string]types.StorageClass{
			"pfx/uploads/u/shard-0/chunk-0.tar.zst": types.StorageClassGlacier,
			"pfx/uploads/u/files/d.txt":             types.StorageClassDeepArchive,
		},
	}
	dv := NewDeepVerifier(m, dl)

	chunks, err := dv.VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.False(t, chunks.Passed(), "nothing was read, so nothing is verified")
	assert.Zero(t, chunks.Missing)
	assert.Equal(t, 1, chunks.Archived)
	require.Len(t, chunks.Chunks, 1)
	assert.Equal(t, ChunkVerifyArchived, chunks.Chunks[0].Status)
	assert.Contains(t, chunks.Chunks[0].Err, "GLACIER")

	files, err := dv.VerifyFiles(context.Background())
	require.NoError(t, err)
	assert.False(t, files.Passed())
	assert.Zero(t, files.Missing, "%+v", files.Files)
	assert.Equal(t, 3, files.Archived)
	assert.Len(t, files.Files, 3)
	for _, fr := range files.Files {
		assert.Equal(t, ChunkVerifyArchived, fr.Status, fr.Path)
		assert.Contains(t, fr.Detail, "restore", fr.Path)
	}
}

// truncatedTarZst is a .tar.zst holding first in full and then a header for
// second whose data stops short, the shape of a chunk cut off mid-member.
func truncatedTarZst(t *testing.T, first, second []byte) []byte {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "first.txt", Mode: 0o644, Size: int64(len(first)), Typeflag: tar.TypeReg}))
	_, err := tw.Write(first)
	require.NoError(t, err)
	require.NoError(t, tw.Flush())
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "second.txt", Mode: 0o644, Size: int64(len(second)), Typeflag: tar.TypeReg}))
	_, err = tw.Write(second[:len(second)/2])
	require.NoError(t, err)
	// No Close: the archive ends mid-member.
	var out bytes.Buffer
	zw, err := zstd.NewWriter(&out)
	require.NoError(t, err)
	_, err = zw.Write(raw.Bytes())
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return out.Bytes()
}

// TestVerifyFiles_ChunkErrorsCountEachFileOnce is part of #1046. A chunk that
// fails partway through its walk used to discard what it had verified and
// label every one of its files MISSING with no reason, and a member stored
// twice was counted twice.
func TestVerifyFiles_ChunkErrorsCountEachFileOnce(t *testing.T) {
	first := []byte("cargoship-1046 the member before the damage")
	second := bytes.Repeat([]byte("cargoship-1046 second "), 64)
	third := []byte("cargoship-1046 a member the walk never reaches")

	t.Run("a chunk that breaks mid-walk keeps what it verified", func(t *testing.T) {
		chunk := truncatedTarZst(t, first, second)
		m := &Manifest{
			Version: ManifestVersion, Bucket: "bkt", Prefix: "pfx",
			CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
			Chunks: []ChunkEntry{{ID: 0, S3Key: "chunk-0"}},
			Files: []FileEntry{
				{Path: "first.txt", S3Key: "chunk-0", Size: int64(len(first)), Checksum: sha256hex(first)},
				{Path: "second.txt", S3Key: "chunk-0", Size: int64(len(second)), Checksum: sha256hex(second)},
				{Path: "third.txt", S3Key: "chunk-0", Size: int64(len(third)), Checksum: sha256hex(third)},
			},
		}
		dl := &fakeDownloader{objects: map[string][]byte{"pfx/chunk-0": chunk}}
		res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
		require.NoError(t, err)
		assert.False(t, res.Passed())
		assert.Equal(t, 3, res.TotalFiles)
		assert.Len(t, res.Files, 3, "each file is reported once: %+v", res.Files)
		assert.Equal(t, 1, res.OK, "first.txt was read in full and matched: %+v", res.Files)
		assert.Equal(t, 2, res.Mismatched, "the chunk is damaged, not absent: %+v", res.Files)
		assert.Zero(t, res.Missing, "%+v", res.Files)
		for _, fr := range res.Files {
			if fr.Path == "third.txt" {
				assert.Contains(t, fr.Detail, "chunk-0", "the reason names the chunk")
			}
		}
	})

	t.Run("duplicates of a chunk that breaks mid-walk", func(t *testing.T) {
		chunk := truncatedTarZst(t, first, second)
		m := &Manifest{
			Version: ManifestVersion, Bucket: "bkt", Prefix: "pfx",
			CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
			Chunks: []ChunkEntry{{ID: 0, S3Key: "chunk-0"}},
			Files: []FileEntry{
				{Path: "first.txt", S3Key: "chunk-0", Size: int64(len(first)), Checksum: sha256hex(first)},
				{Path: "dup-of-first.txt", S3Key: "chunk-0", Size: int64(len(first)), IsDuplicate: true, Checksum: sha256hex(first), Mode: new(uint32(0o644))},
				{Path: "dup-of-third.txt", S3Key: "chunk-0", Size: int64(len(third)), IsDuplicate: true, Checksum: sha256hex(third), Mode: new(uint32(0o644))},
			},
		}
		dl := &fakeDownloader{objects: map[string][]byte{"pfx/chunk-0": chunk}}
		res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
		require.NoError(t, err)
		got := map[string]FileVerifyResult{}
		for _, fr := range res.Files {
			got[fr.Path] = fr
		}
		assert.Equal(t, ChunkVerifyOK, got["dup-of-first.txt"].Status, "its content was read before the break")
		assert.Equal(t, ChunkVerifyMismatch, got["dup-of-third.txt"].Status)
		assert.Contains(t, got["dup-of-third.txt"].Detail, "not a readable archive",
			"the chunk's failure, not 'no file holds its content'")
	})

	t.Run("a member stored twice is counted once", func(t *testing.T) {
		var raw bytes.Buffer
		tw := tar.NewWriter(&raw)
		for i := 0; i < 2; i++ {
			require.NoError(t, tw.WriteHeader(&tar.Header{Name: "first.txt", Mode: 0o644, Size: int64(len(first)), Typeflag: tar.TypeReg}))
			_, err := tw.Write(first)
			require.NoError(t, err)
		}
		require.NoError(t, tw.Close())
		m := &Manifest{
			Version: ManifestVersion, Bucket: "bkt", Prefix: "pfx",
			CompressionType: "none", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
			Chunks: []ChunkEntry{{ID: 0, S3Key: "chunk-0.tar"}},
			Files:  []FileEntry{{Path: "first.txt", S3Key: "chunk-0.tar", Size: int64(len(first)), Checksum: sha256hex(first)}},
		}
		dl := &fakeDownloader{objects: map[string][]byte{"pfx/chunk-0.tar": raw.Bytes()}}
		res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 1, res.TotalFiles)
		assert.Equal(t, 1, res.OK)
		assert.Len(t, res.Files, 1, "%+v", res.Files)
	})

	t.Run("an object that fails mid-read is unreadable, not corrupt", func(t *testing.T) {
		chunk := makeTarZst(t, map[string][]byte{"first.txt": first})
		m := &Manifest{
			Version: ManifestVersion, Bucket: "bkt", Prefix: "pfx",
			CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
			Chunks: []ChunkEntry{{ID: 0, S3Key: "chunk-0"}},
			Files:  []FileEntry{{Path: "first.txt", S3Key: "chunk-0", Size: int64(len(first)), Checksum: sha256hex(first)}},
		}
		dl := &failingBodyDownloader{data: chunk, failAfter: 8}
		res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 1, res.Missing, "%+v", res.Files)
		assert.Zero(t, res.Mismatched)
		require.Len(t, res.Files, 1)
		assert.Contains(t, res.Files[0].Detail, "could not be read")
	})
}

// failingBodyDownloader serves data's first failAfter bytes, then fails the
// read, as a dropped connection does.
type failingBodyDownloader struct {
	data      []byte
	failAfter int
}

func (d *failingBodyDownloader) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	r := io.MultiReader(bytes.NewReader(d.data[:d.failAfter]), errReader{fmt.Errorf("connection reset by peer")})
	return &s3.GetObjectOutput{Body: io.NopCloser(r)}, nil
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestArchivedObject(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		class string
		ok    bool
	}{
		{"typed, with a class", &types.InvalidObjectState{StorageClass: types.StorageClassDeepArchive}, "DEEP_ARCHIVE", true},
		{"wrapped", fmt.Errorf("get: %w", &types.InvalidObjectState{StorageClass: types.StorageClassGlacier}), "GLACIER", true},
		{"generic API error", &smithy.GenericAPIError{Code: "InvalidObjectState"}, "", true},
		{"not found", &types.NoSuchKey{}, "", false},
		{"other", fmt.Errorf("connection reset"), "", false},
	}
	for _, tc := range cases {
		class, _, ok := archivedObject(tc.err)
		assert.Equal(t, tc.ok, ok, tc.name)
		assert.Equal(t, tc.class, class, tc.name)
	}
	assert.Contains(t, archivedDetail("chunk", "k", "", ""), "an archival storage class")
	assert.Contains(t, archivedDetail("chunk", "k", "GLACIER", ""), "the GLACIER storage class")
}
