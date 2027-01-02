package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestKeyNamingRecordedBucket pins what prune's #2154 refusal takes for a
// key that names the bucket a version was copied from: a bucket-qualified
// path or a path-style URL with the recorded bucket in it, as an uploader
// before v0.16.0 recorded each chunk's key, in a chunk, a file or a shard's
// list, which resolves to another object under the bucket prune reads it
// from. A key relative to the prefix, or already scoped under it, as every
// release since v0.16.0 records one, names no bucket, and nor does any key
// of a manifest that records the bucket it is read from, or none.
func TestKeyNamingRecordedBucket(t *testing.T) {
	const (
		relative  = "uploads/u1/shard-0/chunk-0.tar.zst"
		scoped    = "archives/uploads/u1/shard-0/chunk-0.tar.zst"
		qualified = "src/archives/uploads/u1/shard-0/chunk-0.tar.zst"
		pathStyle = "http://127.0.0.1:58194/src/archives/uploads/u1/shard-0/chunk-0.tar.zst"
	)
	chunks := func(keys ...string) []manifest.ChunkEntry {
		var out []manifest.ChunkEntry
		for _, k := range keys {
			out = append(out, manifest.ChunkEntry{S3Key: k})
		}
		return out
	}
	for name, tc := range map[string]struct {
		m      manifest.Manifest
		bucket string
		want   string
	}{
		"a relative key":                {manifest.Manifest{Bucket: "src", Prefix: "archives", Chunks: chunks(relative)}, "dst", ""},
		"a key scoped under the prefix": {manifest.Manifest{Bucket: "src", Prefix: "archives", Chunks: chunks(scoped)}, "dst", ""},
		"a bucket-qualified key":        {manifest.Manifest{Bucket: "src", Prefix: "archives", Chunks: chunks(relative, qualified)}, "dst", qualified},
		"a path-style URL":              {manifest.Manifest{Bucket: "src", Prefix: "archives", Chunks: chunks(pathStyle)}, "dst", pathStyle},
		"read from the bucket it names": {manifest.Manifest{Bucket: "src", Prefix: "archives", Chunks: chunks(qualified, pathStyle)}, "src", ""},
		"no bucket recorded":            {manifest.Manifest{Prefix: "archives", Chunks: chunks(qualified)}, "dst", ""},
		"a file's key": {manifest.Manifest{Bucket: "src", Prefix: "archives",
			Files: []manifest.FileEntry{{S3Key: "archives/a.txt"}, {S3Key: "src/archives/b.txt"}}}, "dst", "src/archives/b.txt"},
		"a shard's key": {manifest.Manifest{Bucket: "src", Prefix: "archives",
			Shards: []manifest.ShardEntry{{ChunkKeys: []string{relative, qualified}}}}, "dst", qualified},
	} {
		t.Run(name, func(t *testing.T) {
			m := tc.m
			assert.Equal(t, tc.want, keyNamingRecordedBucket(&m, tc.bucket))
		})
	}
}

// TestRefuseQualifiedCompaction (the #2437 review, N1): prune refuses only a
// compaction that merges a version whose keys name the bucket it was copied
// from. A plan that compacts nothing, as one with nothing to prune doesn't,
// a version that builds on none, which isn't compacted, and a chain read in
// the bucket its keys name aren't refused.
func TestRefuseQualifiedCompaction(t *testing.T) {
	ctx := context.Background()
	v1 := &manifest.Manifest{UploadID: "v1", Bucket: "src", Prefix: "archives",
		Chunks: []manifest.ChunkEntry{{S3Key: "src/archives/uploads/v1/shard-0/chunk-0.tar.zst"}}}
	v2 := &manifest.Manifest{UploadID: "v2", Bucket: "src", Prefix: "archives", PreviousManifestID: "v1",
		Chunks: []manifest.ChunkEntry{{S3Key: "uploads/v2/shard-0/chunk-0.tar.zst"}}}
	fetch := inMemoryFetch([]*manifest.Manifest{v1, v2})
	assert.NoError(t, refuseQualifiedCompaction(ctx, nil, fetch, "dst"), "nothing compacted")
	assert.NoError(t, refuseQualifiedCompaction(ctx, []string{"v1"}, fetch, "dst"), "v1 builds on none")
	assert.NoError(t, refuseQualifiedCompaction(ctx, []string{"v2"}, fetch, "src"), "read in the bucket its keys name")
	err := refuseQualifiedCompaction(ctx, []string{"v2"}, fetch, "dst")
	require.Error(t, err)
	for _, s := range []string{"compacting version v2 merges version v1", `"src/archives/uploads/v1/shard-0/chunk-0.tar.zst"`,
		`read from bucket "dst"`, "nothing was changed", `if its versions are the ones stored in bucket "src", prune it there`} {
		assert.Contains(t, err.Error(), s)
	}
}

// TestKeyNamingRecordedBucket_TheReleasedFixtures: no manifest the released
// binaries stored (tests/e2e/testdata/archives, #322) reaches prune's check
// of its keys: each, plain or sealed, every version of a chain's too, was
// written by a release before the format floor (#3166), and is refused, with
// the one message, when it is read.
func TestKeyNamingRecordedBucket_TheReleasedFixtures(t *testing.T) {
	root := filepath.Join("..", "..", "..", "tests", "e2e", "testdata", "archives")
	fixtures, err := filepath.Glob(filepath.Join(root, "v*", "*", "fixture.json"))
	require.NoError(t, err)
	require.NotEmpty(t, fixtures)
	for _, fixture := range fixtures {
		dir := filepath.Dir(fixture)
		version, layout := filepath.Base(filepath.Dir(dir)), filepath.Base(dir)
		t.Run(version+"/"+layout, func(t *testing.T) {
			var paths []string
			require.NoError(t, filepath.WalkDir(filepath.Join(dir, "objects"), func(p string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() && (d.Name() == manifest.ManifestFileNameGZ || d.Name() == "manifest.json" ||
					d.Name() == manifest.EncryptedManifestFileNameGZ) {
					paths = append(paths, p)
				}
				return err
			}))
			require.NotEmpty(t, paths)
			for _, p := range paths {
				m, err := manifest.LoadManifestFromFile(p)
				assert.Nil(t, m, p)
				require.Error(t, err, p)
				assert.ErrorIs(t, err, floor.ErrBelow, p)
				assert.Equal(t, floor.ManifestRefusal("manifest").Error(), err.Error(), p)
			}
		})
	}
}
