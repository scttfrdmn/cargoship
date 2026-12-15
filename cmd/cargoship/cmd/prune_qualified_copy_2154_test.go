package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

// TestKeyNamingRecordedBucket_TheReleasedFixtures: of what the released
// binaries stored (tests/e2e/testdata/archives, #322), only the chunked
// uploads of v0.14.0 and v0.15.0 record keys that name their bucket, so only
// a copy of one of them into another bucket is refused; every other
// fixture, chunked or direct, is pruned in the bucket it is copied to, as
// #2090 lets it (TestPrune_CompactsAnOldRootChainRestorably prunes v0.16.1's
// there).
func TestKeyNamingRecordedBucket_TheReleasedFixtures(t *testing.T) {
	root := filepath.Join("..", "..", "..", "tests", "e2e", "testdata", "archives")
	fixtures, err := filepath.Glob(filepath.Join(root, "v*", "*", "fixture.json"))
	require.NoError(t, err)
	require.NotEmpty(t, fixtures)
	for _, path := range fixtures {
		dir := filepath.Dir(path)
		version, layout := filepath.Base(filepath.Dir(dir)), filepath.Base(dir)
		t.Run(version+"/"+layout, func(t *testing.T) {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			var f struct {
				ManifestKey string `json:"manifest_key"`
			}
			require.NoError(t, json.Unmarshal(data, &f))
			m, err := manifest.LoadManifestFromFile(filepath.Join(dir, "objects", filepath.FromSlash(f.ManifestKey)))
			require.NoError(t, err)
			names := (version == "v0.14.0" || version == "v0.15.0") && layout == "chunked"
			if names {
				require.NotEmpty(t, m.Bucket)
			}
			key := keyNamingRecordedBucket(m, "another-bucket")
			assert.Equal(t, names, key != "", "the key %q", key)
			assert.Empty(t, keyNamingRecordedBucket(m, m.Bucket), "in the bucket it records")
		})
	}
}
