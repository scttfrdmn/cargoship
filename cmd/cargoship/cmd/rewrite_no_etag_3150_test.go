package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestCompactionUnguarded pins #3150's rule for a compaction: each version
// of the chain must have been read with its ETag, the compacted one's for
// the write's condition and the others' for the check after it, but for a
// compacted version read at a legacy key, whose compaction is stored where
// the read found nothing.
func TestCompactionUnguarded(t *testing.T) {
	const bucket, prefix = "b", "p"
	chain := []*manifest.Manifest{{UploadID: "v2", PreviousManifestID: "v1"}, {UploadID: "v1"}}
	at := func(id string) string { return manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ) }
	read := func(id, etag string) manifest.ManifestSource {
		return manifest.ManifestSource{Bucket: bucket, Key: at(id), ETag: etag}
	}
	for _, tc := range []struct {
		name    string
		reads   map[string]manifest.ManifestSource
		refused string // what the refusal says; "" for none
	}{
		{"each read with its ETag", map[string]manifest.ManifestSource{"v2": read("v2", `"2"`), "v1": read("v1", `"1"`)}, ""},
		{"the compacted version read with no ETag", map[string]manifest.ManifestSource{"v2": read("v2", ""),
			"v1": read("v1", `"1"`)}, "the write stores s3://b/" + at("v2") + ", where the manifest was read, but the " +
			"store gave no ETag for it"},
		{"a version it merges read with no ETag", map[string]manifest.ManifestSource{"v2": read("v2", `"2"`),
			"v1": read("v1", "")}, "the store gave no ETag for s3://b/" + at("v1") + ", the manifest of version v1, " +
			"which the compaction merges"},
		{"the compacted version read at a legacy key, with no ETag", map[string]manifest.ManifestSource{
			"v2": {Bucket: bucket, Key: "p//uploads/v2/" + manifest.ManifestFileNameGZ}, "v1": read("v1", `"1"`)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := compactionUnguarded(chain, tc.reads, bucket, prefix)
			if tc.refused == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "compacting upload v2 is refused, so nothing of it is stored")
			assert.Contains(t, err.Error(), tc.refused)
		})
	}
}

// TestStampable_AManifestReadWithNoETag pins #3150 of a stamp: a manifest
// read with no ETag is refused before any request, as the stamp, stored on
// condition that it is still the manifest read, has nothing to be on
// condition of. It was a plain write, of which the command warned.
func TestStampable_AManifestReadWithNoETag(t *testing.T) {
	for _, by := range []string{"prune", "delete"} {
		_, err := stampable(context.Background(), by, nil, "b", "p", "v4",
			manifest.ManifestSource{Bucket: "b", Key: "p/uploads/v4/manifest.json.gz"})
		var u *unstampable
		require.ErrorAs(t, err, &u)
		assert.Contains(t, err.Error(), "the store gave no ETag for its manifest s3://b/p/uploads/v4/manifest.json.gz "+
			"when "+by+" read it")
	}
}
