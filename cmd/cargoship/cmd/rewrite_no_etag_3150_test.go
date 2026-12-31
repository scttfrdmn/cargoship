package cmd

import (
	"context"
	"errors"
	"fmt"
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

// TestUndoFailed_ACompactionTheStoreGaveNoETagFor pins the #3184 review,
// round 1, B, 4: an undo refused as the store gave no ETag for the
// compaction (manifest.ErrConditionNotApplicable) says that the compaction
// stands, that it may name chunks that are gone, where the backup is, and
// the one command, quoted for the shell, that puts it back.
func TestUndoFailed_ACompactionTheStoreGaveNoETagFor(t *testing.T) {
	const bucket, id = "b", "u-tgt"
	key := manifest.UploadKey("p", id, manifest.ManifestFileNameGZ)
	bakKey := key + preCompactBackupSuffix
	sent := &manifest.SentObject{Bucket: bucket, Key: key, Body: []byte("the compaction")}
	cause := fmt.Errorf("undo: %w", manifest.ErrConditionNotApplicable)
	err := undoFailed(id, "run-3184", "u-anc", bucket, bakKey, sent, errors.New("its manifest changed"), cause, false)
	require.ErrorIs(t, err, manifest.ErrConditionNotApplicable)
	for _, want := range []string{
		"the compaction stands at s3://" + bucket + "/" + key + ", and it may name chunks that are gone",
		"The version's manifest from before the compaction is kept at s3://" + bucket + "/" + bakKey,
		"First check that the manifest at s3://" + bucket + "/" + key + " is still this compaction",
		"If it is, put the backup back: `aws s3api copy-object --bucket " + shellArg(bucket) + " --key " +
			shellArg(key) + " --copy-source " + shellArg(bucket+"/"+bakKey) + " --metadata-directive REPLACE",
	} {
		assert.Contains(t, err.Error(), want)
	}
}
