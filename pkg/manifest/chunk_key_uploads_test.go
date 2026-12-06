package manifest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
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
		{"prefix uploads, leading slash on key", "uploads", "b", "/" + chunk1637, "uploads/" + chunk1637},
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

		// Keys older writers recorded.
		{"pre-v0.31 direct key under prefix uploads", "uploads", "b", "uploads/d/a.txt", "uploads/d/a.txt"},
		{"pre-v0.16 URL, virtual-hosted, prefix uploads", "uploads", "b",
			"https://b.s3.us-west-2.amazonaws.com/uploads/" + chunk1637, "uploads/" + chunk1637},
		{"pre-v0.16 URL, path-style, prefix uploads", "uploads", "b",
			"http://127.0.0.1:9000/b/uploads/" + chunk1637, "uploads/" + chunk1637},
		{"pre-v0.16 URL, path-style, bucket uploads, prefix p", "p", "uploads",
			"http://127.0.0.1:9000/uploads/p/" + chunk1637, "p/" + chunk1637},
		{"pre-v0.16 URL, path-style, bucket uploads, bucket root", "", "uploads",
			"http://127.0.0.1:9000/uploads/" + chunk1637, chunk1637},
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
	m, store := legacySlashedArchive(t, false)
	object := store.objects["backups//uploads/20261128-legacy/shard-0/chunk-0.tar.zst"]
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
			stats, err := se.BatchRestore(context.Background(), []string{"data/a.txt", "data/b.txt"}, dest)
			require.NoError(t, err)
			require.Equal(t, int64(0), stats.Failed, "errors: %v", stats.Errors)
			assert.Equal(t, int64(2), stats.Restored)
			for _, f := range legacyFiles {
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

// TestPlanKeepLast_PriorKeys (#1637): under the prefix "uploads" a chunk a
// balance before #1637 made may be where the resolution of that time named
// it. A kept version protects it there too, and a pruned one's goes with it,
// paired with the keys that say whether it is the pruned version's.
func TestPlanKeepLast_PriorKeys(t *testing.T) {
	v1, v2, v3, _ := buildChain3()
	for _, m := range []*Manifest{v1, v2, v3} {
		m.Prefix, m.Bucket = "uploads", "bkt"
		for i := range m.Files {
			m.Files[i].S3Key = "uploads/" + m.UploadID + "/shard-0/chunk-rebalance-0.tar.zst"
		}
		for i := range m.Chunks {
			m.Chunks[i].S3Key = "uploads/" + m.UploadID + "/shard-0/chunk-rebalance-0.tar.zst"
		}
	}
	plan, err := PlanKeepLast(context.Background(), []*Manifest{v1, v2, v3}, 1,
		chainFetch(map[string]*Manifest{"u1": v1, "u2": v2, "u3": v3}))
	require.NoError(t, err)

	assert.Equal(t, []string{"uploads/uploads/u1/shard-0/chunk-rebalance-0.tar.zst"}, plan.PrunableObjectKeys())
	assert.Equal(t, map[string][]string{"uploads/u1/shard-0/chunk-rebalance-0.tar.zst": {
		"uploads/uploads/u1/shard-0/chunk-rebalance-0.tar.zst", "uploads//uploads/u1/shard-0/chunk-rebalance-0.tar.zst",
	}}, plan.PrunablePriorKeys())
	for _, id := range []string{"u2", "u3"} {
		for _, k := range []string{"uploads/uploads/", "uploads//uploads/", "uploads/"} {
			assert.True(t, plan.KeepObjectKeys[k+id+"/shard-0/chunk-rebalance-0.tar.zst"], "a kept version's object at %s%s/…", k, id)
		}
	}
}

// TestObjectKeys_PriorObjectKey: a chunk has a prior key only where a writer
// may have stored it there (ObjectKeys), computed from the key the manifest
// records.
func TestObjectKeys_PriorObjectKey(t *testing.T) {
	const rebalanced = "uploads/20261205-0123456789abcdef/shard-1/chunk-rebalance-3.tar.zst"
	const id = "20261205-0123456789abcdef"
	tests := []struct {
		name, version, recorded, read, bucket, s3Key string
		key, prior                                   string // prior "" for none
	}{
		{"rebalanced chunk, prefix uploads", ManifestVersion, "uploads", "uploads", "b", rebalanced, "uploads/" + rebalanced, rebalanced},
		{"rebalanced chunk, trailing slash", ManifestVersion, "uploads/", "uploads/", "b", rebalanced, "uploads/" + rebalanced, rebalanced},
		{"rebalanced chunk, bucket uploads, prefix p", ManifestVersion, "p", "p", "uploads", rebalanced,
			"p/" + rebalanced, "p/" + id + "/shard-1/chunk-rebalance-3.tar.zst"},
		{"rebalanced chunk, bucket uploads, bucket root", ManifestVersion, "", "", "uploads", rebalanced,
			rebalanced, id + "/shard-1/chunk-rebalance-3.tar.zst"},
		{"rebalanced chunk, read where it was copied", ManifestVersion, "uploads", "moved", "b", rebalanced,
			"moved/" + rebalanced, "moved/" + id + "/shard-1/chunk-rebalance-3.tar.zst"},
		{"rebalanced chunk, resolutions agree", ManifestVersion, "p", "p", "b", rebalanced, "p/" + rebalanced, ""},
		{"rebalanced chunk, nested prefix a/uploads", ManifestVersion, "a/uploads", "a/uploads", "b", rebalanced, "a/uploads/" + rebalanced, ""},
		{"rebalanced chunk recorded scoped", ManifestVersion, "uploads", "uploads", "b", "uploads/" + rebalanced, "uploads/" + rebalanced, ""},
		{"an uploader's chunk, prefix uploads", ManifestVersion, "uploads", "uploads", "b", chunk1637, "uploads/" + chunk1637, ""},
		{"an uploader's chunk, bucket uploads, bucket root", ManifestVersion, "", "", "uploads", chunk1637, chunk1637, ""},
		// An uploader before v0.16.0 may have recorded a scheme-less
		// bucket-qualified Location at the root of a bucket named "uploads".
		{"bucket-qualified chunk before format 2.1", "2.0", "", "", "uploads", "uploads/" + chunk1637, "uploads/" + chunk1637, chunk1637},
		{"bucket-qualified chunk before format 2.1, copied", "2.0", "", "moved", "uploads", "uploads/" + chunk1637,
			"moved/uploads/" + chunk1637, "moved/" + chunk1637},
		{"bucket-qualified chunk, format 2.1", "2.1", "", "", "uploads", "uploads/" + chunk1637, "uploads/" + chunk1637, ""},
		{"bucket-qualified chunk before format 2.1, another bucket", "2.0", "", "", "b", "uploads/" + chunk1637, "uploads/" + chunk1637, ""},
		{"URL before format 2.1", "2.0", "", "", "uploads", "https://uploads.s3.amazonaws.com/" + chunk1637, chunk1637, ""},
		{"before format 2.1 under a prefix", "2.0", "uploads", "uploads", "b", chunk1637, "uploads/" + chunk1637, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Manifest{Version: tt.version, Bucket: tt.bucket, Prefix: tt.recorded,
				Chunks: []ChunkEntry{{S3Key: tt.s3Key}}, Files: []FileEntry{{Path: "a", S3Key: tt.s3Key}}}
			k := NewObjectKeys(m, tt.read)
			key := k.Key(tt.s3Key)
			assert.Equal(t, tt.key, key)
			prior, ok := k.PriorObjectKey(key)
			assert.Equal(t, tt.prior != "", ok)
			assert.Equal(t, tt.prior, prior)
			if ok {
				assert.Equal(t, prior, k.Alternates(key)[len(k.Alternates(key))-1], "the prior key is the last alternate")
			} else {
				assert.NotContains(t, k.Alternates(key), resolveBefore1637(tt.recorded, tt.bucket, tt.s3Key), "no alternate is the prior resolution's")
			}
		})
	}
}

// TestObjectKeys_DirectKeys: a direct upload's file keys are full keys before
// format 2.2, which are never joined with the prefix, and have no prior key.
func TestObjectKeys_DirectKeys(t *testing.T) {
	tests := []struct {
		name, version, recorded, read, bucket, s3Key, want string
	}{
		{"chunk-shaped path, format 2.1", "2.1", "uploads", "uploads", "b", "uploads/d/shard-0/chunk-7.bin", "uploads/d/shard-0/chunk-7.bin"},
		{"chunk-shaped path, format 2.1, copied", "2.1", "uploads", "moved", "b", "uploads/d/shard-0/chunk-7.bin", "moved/d/shard-0/chunk-7.bin"},
		{"chunk-shaped path, unversioned", "", "uploads", "uploads", "b", "uploads/d/shard-0/chunk-7.bin", "uploads/d/shard-0/chunk-7.bin"},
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
			_, ok := k.PriorObjectKey(key)
			assert.False(t, ok, "a direct upload's file has no prior key")
			for _, alt := range k.Alternates(key) {
				legacy, _ := LegacySlashedKey(tt.read, key)
				assert.Equal(t, legacy, alt, "the only other key is the pre-#1012 one")
			}
		})
	}
}

// TestUnrecordableFullKeys: a merged chain whose root is a direct upload
// before v0.31.0 holds full keys it can't record in this build's format, so
// compaction refuses it; a chain whose keys resolve alike either way can be
// compacted.
func TestUnrecordableFullKeys(t *testing.T) {
	const shaped = "uploads/d/shard-0/chunk-7.bin"
	root := &Manifest{Version: "2.1", UploadID: "u1", DatasetID: "u1", VersionOrdinal: 1, Bucket: "b", Prefix: "uploads",
		Files: []FileEntry{fileEntry("d/shard-0/chunk-7.bin", shaped, 1), fileEntry("x.txt", "uploads/x.txt", 1)}}
	delta := &Manifest{Version: ManifestVersion, UploadID: "u2", DatasetID: "u1", VersionOrdinal: 2, PreviousManifestID: "u1",
		Bucket: "b", Prefix: "uploads", Files: []FileEntry{fileEntry("y.txt", "uploads/u2/files/y.txt", 2)}}

	assert.Nil(t, UnrecordableFullKeys(root), "read back, a pre-2.2 direct upload's keys are full keys again")
	merged := MergeChain([]*Manifest{delta, root})
	require.Len(t, merged.Files, 3)
	assert.Equal(t, []string{"d/shard-0/chunk-7.bin"}, UnrecordableFullKeys(merged))
	k := NewObjectKeys(merged, merged.Prefix)
	for _, f := range merged.Files {
		assert.Equal(t, f.S3Key, k.Key(f.S3Key), "%s resolves as the manifest that recorded it did", f.Path)
	}

	root.Files = root.Files[1:]
	assert.Empty(t, UnrecordableFullKeys(MergeChain([]*Manifest{delta, root})))
}

// priorArchive returns a manifest under prefix in bucket whose one object,
// recorded as key, is stored only where the resolution before #1637 named it.
// direct makes it a direct upload's file, else a chunk.
func priorArchive(t *testing.T, bucket, prefix, key string, direct bool) (*Manifest, *s3Store, string) {
	t.Helper()
	m, store, _ := chunkedArchive1637(t, bucket, prefix)
	var object []byte
	for _, b := range store.objects {
		object = b
	}
	if direct {
		object = legacyFiles[0].content
		m.Chunks, m.TotalChunks, m.FormatFeatures = nil, 0, nil
		m.Files = []FileEntry{{Path: legacyFiles[0].name, Size: int64(len(object)), ModTime: m.Files[0].ModTime,
			Checksum: sha256hex(object)}}
	}
	for i := range m.Files {
		m.Files[i].S3Key = key
	}
	for i := range m.Chunks {
		m.Chunks[i].S3Key = key
	}
	if direct {
		m.Version = "2.1" // a direct upload before v0.31.0
	}
	at := resolveBefore1637(prefix, bucket, key)
	require.NotEqual(t, at, ResolveObjectKey(prefix, bucket, key), "the test needs a key the two resolutions disagree on")
	return m, &s3Store{objects: map[string][]byte{at: object}}, at
}

// TestRestoreVerify_PriorObjectKey: an object stored where the resolution
// before #1637 named it still restores and verifies. Rebalance from v0.42.0 wrote
// the chunks it made where that resolution named; a direct upload before
// v0.31.0 under the prefix "uploads" recorded the full key of a file at
// "d/shard-0/chunk-7.bin", which is read as that full key.
func TestRestoreVerify_PriorObjectKey(t *testing.T) {
	tests := []struct {
		name, bucket, prefix, key string
		direct                    bool
	}{
		{"direct upload before v0.31.0", "b", "uploads", "uploads/d/shard-0/chunk-7.bin", true},
		{"rebalanced chunk, prefix uploads", "b", "uploads", "uploads/20261205-0123456789abcdef/shard-1/chunk-rebalance-3.tar.zst", false},
		{"rebalanced chunk, bucket uploads", "uploads", "p", "uploads/20261205-0123456789abcdef/shard-1/chunk-rebalance-3.tar.zst", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, store, at := priorArchive(t, tt.bucket, tt.prefix, tt.key, tt.direct)
			paths := make([]string, len(m.Files))
			for i := range m.Files {
				paths[i] = m.Files[i].Path
			}
			se := NewSelectiveExtractor(m, store, 0)
			resolved := se.ChunkKeysForPaths(paths)
			require.Len(t, resolved, 1)
			if tt.direct {
				assert.Equal(t, at, resolved[0], "a full key is the object key")
			} else {
				assert.Contains(t, se.AlternateObjectKeys(resolved[0]), at, "the Glacier pre-flight looks there too")
			}

			stats, err := se.BatchRestore(context.Background(), paths, t.TempDir())
			require.NoError(t, err)
			require.Equal(t, int64(0), stats.Failed, "errors: %v", stats.Errors)
			assert.Equal(t, int64(len(paths)), stats.Restored)
			assert.Equal(t, resolved[0], store.askedFor()[0], "the current resolution is tried first")

			dv := NewDeepVerifier(m, store)
			if !tt.direct {
				chunks, err := dv.VerifyChunks(context.Background())
				require.NoError(t, err)
				assert.True(t, chunks.Passed(), "chunks: %+v", chunks.Chunks)
			}
			files, err := dv.VerifyFiles(context.Background())
			require.NoError(t, err)
			assert.True(t, files.Passed(), "files: %+v", files.Files)
		})
	}
}

// TestRestoreVerify_PriorObjectKeyWithoutListBucket: S3 answers a read of a
// missing key 403 AccessDenied, not 404, to a caller without s3:ListBucket. An
// object stored where the resolution before #1637 named it restored for that
// caller before #1637 moved its key, so it must still restore and verify; an
// object missing everywhere fails with the 403 its key got.
func TestRestoreVerify_PriorObjectKeyWithoutListBucket(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	tests := []struct {
		name, key string
		direct    bool
	}{
		{"direct upload before v0.31.0", "uploads/d/shard-0/chunk-7.bin", true},
		{"rebalanced chunk, prefix uploads", "uploads/20261205-0123456789abcdef/shard-1/chunk-rebalance-3.tar.zst", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, store, _ := priorArchive(t, "b", "uploads", tt.key, tt.direct)
			store.err = denied
			paths := make([]string, len(m.Files))
			for i := range m.Files {
				paths[i] = m.Files[i].Path
			}
			stats, err := NewSelectiveExtractor(m, store, 0).BatchRestore(context.Background(), paths, t.TempDir())
			require.NoError(t, err)
			require.Equal(t, int64(0), stats.Failed, "errors: %v", stats.Errors)
			assert.Equal(t, int64(len(paths)), stats.Restored)

			dv := NewDeepVerifier(m, store)
			if !tt.direct {
				chunks, err := dv.VerifyChunks(context.Background())
				require.NoError(t, err)
				assert.True(t, chunks.Passed(), "chunks: %+v", chunks.Chunks)
			}
			files, err := dv.VerifyFiles(context.Background())
			require.NoError(t, err)
			assert.True(t, files.Passed(), "files: %+v", files.Files)
		})
	}

	t.Run("missing everywhere", func(t *testing.T) {
		m, store, at := chunkedArchive1637(t, "b", "uploads")
		store.objects = map[string][]byte{}
		store.err = denied
		stats, err := NewSelectiveExtractor(m, store, 0).BatchRestore(context.Background(), []string{"data/a.txt"}, t.TempDir())
		require.NoError(t, err)
		assert.Equal(t, int64(1), stats.Failed)
		require.NotEmpty(t, stats.Errors)
		assert.Equal(t, []string{at, "uploads//" + chunk1637}, store.askedFor(), "every location is tried, and only an uploader's chunk's")
		assert.Contains(t, stats.Errors[0], "AccessDenied")
		assert.NotContains(t, stats.Errors[0], "either", "the 403 is reported as it is, not as a miss")
	})
}

// TestRestoreVerify_BucketQualifiedKeyAtBucketRoot: in a bucket named
// "uploads", at the bucket root, a key under "uploads/" is taken for the object
// key (#1637), which every current writer records there. An uploader before
// v0.16.0 recorded the Location the server returned for a multipart upload,
// and a server that returns a bucket-qualified path without its scheme left
// "uploads/<key>" for the object at <key>: readers look there too.
func TestRestoreVerify_BucketQualifiedKeyAtBucketRoot(t *testing.T) {
	m, store, at := chunkedArchive1637(t, "uploads", "")
	require.Equal(t, chunk1637, at)
	m.Version = "2.0" // an uploader before v0.16.0 wrote it
	qualified := "uploads/" + chunk1637
	m.Chunks[0].S3Key = qualified
	paths := make([]string, len(m.Files))
	for i := range m.Files {
		m.Files[i].S3Key = qualified
		paths[i] = m.Files[i].Path
	}

	stats, err := NewSelectiveExtractor(m, store, 0).BatchRestore(context.Background(), paths, t.TempDir())
	require.NoError(t, err)
	require.Equal(t, int64(0), stats.Failed, "errors: %v", stats.Errors)
	assert.Equal(t, int64(len(paths)), stats.Restored)
	assert.Equal(t, qualified, store.askedFor()[0], "the key as recorded is tried first")

	chunks, err := NewDeepVerifier(m, store).VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.True(t, chunks.Passed(), "chunks: %+v", chunks.Chunks)
}

// failingStore is an s3Store whose GetObject of each key in errs fails with
// that error.
type failingStore struct {
	*s3Store
	errs map[string]error
}

func (s failingStore) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if err := s.errs[aws.ToString(in.Key)]; err != nil {
		s.mu.Lock()
		s.asked = append(s.asked, aws.ToString(in.Key))
		s.mu.Unlock()
		return nil, err
	}
	return s.s3Store.GetObject(ctx, in, opts...)
}

// TestRestore_AlternatesPastAnError: a read that is NotFound at its key tries
// every other location, even after one of them fails with another error, and
// reports that error only when no location holds the object. A chunk of an
// archive that records "uploads/" (a sync before #1012) has two: its pre-#1012
// key and, for one a balance wrote before #1637, its prior key.
func TestRestore_AlternatesPastAnError(t *testing.T) {
	slowDown := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}
	slashed := "uploads//" + rebalanced1637
	tests := []struct {
		name      string
		stored    bool // the chunk is at its prior key
		wantError string
	}{
		{"found at the prior key", true, ""},
		{"found nowhere", false, "SlowDown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, store, at := rebalancedArchive1637(t, "b", "uploads")
			m.Prefix = "uploads/"
			object := store.objects[at]
			store.objects = map[string][]byte{}
			if tt.stored {
				store.objects[rebalanced1637] = object
			}
			s := failingStore{s3Store: store, errs: map[string]error{slashed: slowDown}}
			paths := make([]string, len(m.Files))
			for i := range m.Files {
				paths[i] = m.Files[i].Path
			}

			stats, err := NewSelectiveExtractor(m, s, 0).BatchRestore(context.Background(), paths, t.TempDir())
			require.NoError(t, err)
			asked := store.askedFor()
			require.GreaterOrEqual(t, len(asked), 3, "every location is tried: asked for %v", asked)
			assert.Equal(t, []string{at, slashed, rebalanced1637}, asked[:3], "every location is tried, in order")
			if tt.wantError == "" {
				require.Equal(t, int64(0), stats.Failed, "errors: %v", stats.Errors)
				assert.Equal(t, int64(len(paths)), stats.Restored)
				return
			}
			assert.Equal(t, int64(len(paths)), stats.Failed)
			require.NotEmpty(t, stats.Errors)
			assert.Contains(t, stats.Errors[0], tt.wantError, "the error that isn't NotFound is the one reported")
		})
	}
}

// TestRestore_ChunkKeyUnderUploadsMissingEverywhere: a chunk at none of its
// locations still fails, naming every key tried.
func TestRestore_ChunkKeyUnderUploadsMissingEverywhere(t *testing.T) {
	tests := []struct {
		name    string
		archive func(t *testing.T, bucket, prefix string) (*Manifest, *s3Store, string)
		alts    []string
	}{
		{"an uploader's chunk", chunkedArchive1637, []string{"uploads//" + chunk1637}},
		{"a chunk balance made", rebalancedArchive1637, []string{"uploads//" + rebalanced1637, rebalanced1637}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, store, at := tt.archive(t, "b", "uploads")
			store.objects = map[string][]byte{}
			stats, err := NewSelectiveExtractor(m, store, 0).BatchRestore(context.Background(), []string{"data/a.txt"}, t.TempDir())
			require.NoError(t, err)
			assert.Equal(t, int64(1), stats.Failed)
			require.NotEmpty(t, stats.Errors)
			quoted := make([]string, len(tt.alts))
			for i, alt := range tt.alts {
				quoted[i] = `"` + alt + `"`
			}
			assert.Contains(t, stats.Errors[0], `(at "`+at+`", and not at `+strings.Join(quoted, " or ")+` either)`)
			assert.Equal(t, append([]string{at}, tt.alts...), store.askedFor())
		})
	}
}

// rebalanced1637 is the relative key of a chunk balance --execute made.
const rebalanced1637 = "uploads/20261205-0123456789abcdef/shard-1/chunk-rebalance-3.tar.zst"

// rebalancedArchive1637 is chunkedArchive1637 for a chunk balance --execute
// made, which a balance before #1637 may have stored at its prior key.
func rebalancedArchive1637(t *testing.T, bucket, prefix string) (*Manifest, *s3Store, string) {
	t.Helper()
	m, store, at := chunkedArchive1637(t, bucket, prefix)
	object := store.objects[at]
	m.Chunks[0].S3Key = rebalanced1637
	for i := range m.Files {
		m.Files[i].S3Key = rebalanced1637
	}
	at = ResolveObjectKey(prefix, bucket, rebalanced1637)
	return m, &s3Store{objects: map[string][]byte{at: object}}, at
}

// TestSelectiveExtractor_AlternateObjectKeys: the Glacier pre-flight looks at
// every other location of a chunk, in the downloads' order. A chunk of an
// archive under "uploads/" written before #1012 is at its slashed key, and one
// a balance before #1637 made is at its prior key; an archive can have both.
func TestSelectiveExtractor_AlternateObjectKeys(t *testing.T) {
	for _, prefix := range []string{"uploads", "uploads/"} {
		m, _, at := rebalancedArchive1637(t, "b", prefix)
		want := []string{"uploads//" + rebalanced1637, rebalanced1637}
		assert.Equal(t, want, NewSelectiveExtractor(m, &s3Store{}, 0).AlternateObjectKeys(at), "prefix %q", prefix)
		assert.Equal(t, want, NewObjectKeys(m, m.Prefix).Alternates(at), "prefix %q", prefix)

		m, _, at = chunkedArchive1637(t, "b", prefix)
		assert.Equal(t, []string{"uploads//" + chunk1637}, NewSelectiveExtractor(m, &s3Store{}, 0).AlternateObjectKeys(at),
			"an uploader's chunk has only the pre-#1012 key")
	}

	m, _, at := rebalancedArchive1637(t, "b", "a/uploads")
	assert.Equal(t, []string{"a/uploads//" + rebalanced1637}, NewObjectKeys(m, m.Prefix).Alternates(at),
		"where the resolutions agree there is only the pre-#1012 key")
	m, _, at = rebalancedArchive1637(t, "b", "")
	assert.Empty(t, NewObjectKeys(m, m.Prefix).Alternates(at), "a bucket root of another bucket has none")
}
