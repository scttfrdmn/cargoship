package manifest

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The uploaders write a chunk to prefix + "/" + its recorded key, which is
// relative: "uploads/<id>/shard-<n>/chunk-<n>.tar.zst" (#1637). Under a prefix
// named "uploads" that key already starts with the prefix, and in a bucket named
// "uploads" it already starts with the bucket, and the resolver took it for a
// key that was already scoped or bucket-qualified. Every chunked archive there
// resolved to an object that doesn't exist.

const (
	chunk1637  = "uploads/20261205-0123456789abcdef/shard-0/chunk-0.tar.zst"
	direct1637 = "uploads/20261205-0123456789abcdef/files/d/a.txt"
)

func TestResolveObjectKey_RelativeChunkKeyUnderUploads(t *testing.T) {
	tests := []struct {
		name, prefix, bucket, s3Key, want string
	}{
		{"prefix uploads", "uploads", "b", chunk1637, "uploads/" + chunk1637},
		{"prefix uploads, trailing slash", "uploads/", "b", chunk1637, "uploads/" + chunk1637},
		{"prefix uploads/<id>", "uploads/20261205-0123456789abcdef", "b", chunk1637, "uploads/20261205-0123456789abcdef/" + chunk1637},
		{"prefix a/uploads", "a/uploads", "b", chunk1637, "a/uploads/" + chunk1637},
		{"rebalanced chunk, prefix uploads", "uploads", "b",
			"uploads/20261205-0123456789abcdef/shard-3/chunk-rebalance-7.tar",
			"uploads/uploads/20261205-0123456789abcdef/shard-3/chunk-rebalance-7.tar"},
		{"bucket uploads, prefix p", "p", "uploads", chunk1637, "p/" + chunk1637},
		{"bucket uploads, bucket root", "", "uploads", chunk1637, chunk1637},
		{"bucket uploads, prefix uploads", "uploads", "uploads", chunk1637, "uploads/" + chunk1637},
		{"bucket uploads, direct upload at the bucket root", "", "uploads", direct1637, direct1637},

		// Already-scoped keys the current writers record keep resolving to themselves.
		{"direct upload under prefix uploads", "uploads", "b", "uploads/" + direct1637, "uploads/" + direct1637},
		{"direct upload, bucket uploads, prefix p", "p", "uploads", "p/" + direct1637, "p/" + direct1637},
		{"relocated chunk under prefix uploads", "uploads", "b", "uploads/" + chunk1637, "uploads/" + chunk1637},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveObjectKey(tt.prefix, tt.bucket, tt.s3Key)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, got, ResolveObjectKey(tt.prefix, tt.bucket, got), "resolution must be idempotent")
		})
	}
}

// TestResolveObjectKeyAt_RelativeChunkKeyUnderUploads: an archive recorded
// under "uploads" and read from where it was copied resolves under the read
// prefix, and one read where it was written resolves as ResolveObjectKey does.
func TestResolveObjectKeyAt_RelativeChunkKeyUnderUploads(t *testing.T) {
	assert.Equal(t, "uploads/"+chunk1637, ResolveObjectKeyAt("uploads", "uploads", "b", chunk1637))
	assert.Equal(t, "moved/"+chunk1637, ResolveObjectKeyAt("uploads", "moved", "b", chunk1637))
	assert.Equal(t, "uploads/"+chunk1637, ResolveObjectKeyAt("p", "uploads", "b", chunk1637))
	assert.Equal(t, "p/"+chunk1637, ResolveObjectKeyAt("p", "p", "uploads", chunk1637))
}

// chunkedArchive1637 returns a one-chunk archive recorded under prefix in
// bucket, and a store holding the chunk where the uploader writes it.
func chunkedArchive1637(t *testing.T, bucket, prefix string) (*Manifest, *s3Store, string) {
	t.Helper()
	m, object := oneChunkArchive(t, false)
	require.NotEmpty(t, object)
	m.Bucket, m.Prefix, m.UploadID = bucket, prefix, "20261205-0123456789abcdef"
	m.Chunks[0].S3Key = chunk1637
	for i := range m.Files {
		m.Files[i].S3Key = chunk1637
	}
	at := chunk1637
	if p := NormalizePrefix(prefix); p != "" {
		at = p + "/" + chunk1637
	}
	return m, &s3Store{objects: map[string][]byte{at: object}}, at
}

var layouts1637 = []struct{ name, bucket, prefix string }{
	{"prefix uploads", "b", "uploads"},
	{"prefix a/uploads", "b", "a/uploads"},
	{"bucket uploads, prefix p", "uploads", "p"},
	{"bucket uploads, bucket root", "uploads", ""},
}

// TestBatchRestore_ChunkKeyUnderUploads is #1637 for restore: the chunk is
// fetched from where the uploader wrote it, and the pre-flight names that key.
func TestBatchRestore_ChunkKeyUnderUploads(t *testing.T) {
	for _, l := range layouts1637 {
		t.Run(l.name, func(t *testing.T) {
			m, store, at := chunkedArchive1637(t, l.bucket, l.prefix)
			se := NewSelectiveExtractor(m, store, 0)
			assert.Equal(t, []string{at}, se.AllChunkKeys())
			assert.Equal(t, []string{at}, se.ChunkKeysForPaths([]string{"data/a.txt"}))

			dest := t.TempDir()
			stats, err := se.BatchRestore(restoreCtx(t), []string{"data/a.txt", "data/b.txt"}, dest)
			require.NoError(t, err)
			require.Equal(t, int64(0), stats.Failed, "errors: %v", stats.Errors)
			assert.Equal(t, int64(2), stats.Restored)
			for _, f := range oneChunkFiles {
				got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(f.name)))
				require.NoError(t, err)
				assert.Equal(t, f.content, got)
			}
			assert.Equal(t, at, store.askedFor()[0], "the uploader's key is tried first")
		})
	}
}

// TestDeepVerify_ChunkKeyUnderUploads is #1637 for verify --deep.
func TestDeepVerify_ChunkKeyUnderUploads(t *testing.T) {
	for _, l := range layouts1637 {
		t.Run(l.name, func(t *testing.T) {
			m, store, _ := chunkedArchive1637(t, l.bucket, l.prefix)
			dv := NewDeepVerifier(m, store)
			chunks, err := dv.VerifyChunks(context.Background())
			require.NoError(t, err)
			assert.True(t, chunks.Passed(), "chunks: %+v", chunks.Chunks)
			files, err := dv.VerifyFiles(context.Background())
			require.NoError(t, err)
			assert.True(t, files.Passed(), "files: %+v", files.Files)
		})
	}
}

// TestObjectKeys_ChunkKeyUnderUploads is #1637 for delete and prune: the keys
// they delete, and the keys they protect, are the objects the uploader wrote.
func TestObjectKeys_ChunkKeyUnderUploads(t *testing.T) {
	for _, l := range layouts1637 {
		t.Run(l.name, func(t *testing.T) {
			m, _, at := chunkedArchive1637(t, l.bucket, l.prefix)
			assert.Equal(t, []string{at}, OwnObjectKeys(m, l.prefix), "delete")
			assert.Equal(t, []string{at}, objectKeysOf(m), "prune")
			plan := &PrunePlan{Prune: []*Manifest{m}, KeepObjectKeys: map[string]bool{}}
			assert.Equal(t, []string{at}, plan.PrunableObjectKeys())
		})
	}
}

// TestObjectKeys_DirectKeys: a direct upload's file keys resolve as a
// chunk's do. #3166: the full keys of a direct upload before format 2.2 are
// refused with its manifest, so a chunk-shaped path is joined with the
// prefix.
func TestObjectKeys_DirectKeys(t *testing.T) {
	tests := []struct {
		name, version, recorded, read, bucket, s3Key, want string
	}{
		{"chunk-shaped path, format 2.2", "2.2", "uploads", "uploads", "b", "uploads/d/shard-0/chunk-7.bin", "uploads/uploads/d/shard-0/chunk-7.bin"},
		{"bucket uploads, bucket root, format 2.1", "2.1", "", "", "uploads", direct1637, direct1637},
		{"current writer, bucket uploads, bucket root", ManifestVersion, "", "", "uploads", direct1637, direct1637},
		{"current writer, prefix uploads", ManifestVersion, "uploads", "uploads", "b", "uploads/" + direct1637, "uploads/" + direct1637},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Manifest{Version: tt.version, Bucket: tt.bucket, Prefix: tt.recorded,
				Files: []FileEntry{{Path: "a", S3Key: tt.s3Key}}}
			k := NewObjectKeys(m, tt.read)
			key := k.Key(tt.s3Key)
			assert.Equal(t, tt.want, key)
		})
	}
}

// TestRestore_ChunkKeyUnderUploadsMissingEverywhere: a chunk that isn't at
// its key fails, naming the key. #3168: no other key is tried.
func TestRestore_ChunkKeyUnderUploadsMissingEverywhere(t *testing.T) {
	m, store, at := chunkedArchive1637(t, "b", "uploads")
	store.objects = map[string][]byte{}
	stats, err := NewSelectiveExtractor(m, store, 0).BatchRestore(restoreCtx(t), []string{"data/a.txt"}, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Failed)
	require.NotEmpty(t, stats.Errors)
	assert.Contains(t, stats.Errors[0], `(at "`+at+`")`)
	assert.Equal(t, []string{at}, store.askedFor())
}
