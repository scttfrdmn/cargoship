package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// legacyKeys gives each entry of m that upload id stored a key outside the
// uploads/<id>/ of any upload: legacy/<id>/<rest>, as a layout this release
// doesn't attribute to an upload names an object.
func legacyKeys(m *manifest.Manifest, id string) {
	under := "uploads/" + id + "/"
	re := func(key string) string {
		if rest, ok := strings.CutPrefix(key, under); ok {
			return "legacy/" + id + "/" + rest
		}
		return key
	}
	for i := range m.Files {
		m.Files[i].S3Key = re(m.Files[i].S3Key)
	}
	for i := range m.Chunks {
		m.Chunks[i].S3Key = re(m.Chunks[i].S3Key)
	}
}

// TestRebalanceShards_RefusesAnEntryWhoseUploadItCantTell pins the review of
// #2665, finding A. Of a version dataset prune compacted, an entry of a
// version it merged whose key names no upload under the manifest's prefix
// was taken to be the version's own (manifest.EntryOwners): a balance
// counted v1's a.dat in v2's shard 0 and moved it, writing it again under
// v2's root, and deleted v1's chunk once it was vacated, which #2659 was
// to close. A balance can't tell whether it is the version's own or another
// upload's, so it refuses before it reads or writes anything, as --execute
// and as a dry run.
func TestRebalanceShards_RefusesAnEntryWhoseUploadItCantTell(t *testing.T) {
	v1 := syncedVersion("v1", "", 2, placed{"/s/a.dat", 0, 100})
	v2 := syncedVersion("v2", "v1", 2, placed{"/s/g.dat", 0, 300}, placed{"/s/h.dat", 0, 300})
	for _, dry := range []bool{true, false} {
		m := manifest.MergeChain([]*manifest.Manifest{v2, v1})
		legacyKeys(m, "v1")
		require.Len(t, m.Files, 3)

		result, err := RebalanceShards(context.Background(), m, &RebalanceConfig{ImbalanceThreshold: 1.5, DryRun: dry})
		var moved []string
		if result != nil && result.Plan != nil {
			for _, mv := range result.Plan.Moves {
				moved = append(moved, mv.File.Path+" ("+mv.File.S3Key+")")
			}
		}
		var refused *RefusalError
		require.True(t, errors.As(err, &refused), "dry run %v: err = %v, moves %v", dry, err, moved)
		assert.Contains(t, err.Error(), "legacy/v1/shard-0/chunk-0.tar")
		assert.Contains(t, err.Error(), "nothing was read or written")
		assert.Nil(t, result)
	}

	t.Run("the analysis says so", func(t *testing.T) {
		m := manifest.MergeChain([]*manifest.Manifest{v2, v1})
		legacyKeys(m, "v1")
		b, err := AnalyzeShardBalance(m, 1.5)
		require.NoError(t, err)
		assert.Equal(t, 2, b.UnattributedEntries, "a.dat's entry and its chunk's")
		assert.Equal(t, []string{"legacy/v1/shard-0/chunk-0.tar"}, b.UnattributedKeys)
		assert.Zero(t, b.OtherUploadsFiles)
		sizes := map[int]int64{}
		for _, s := range b.ShardStats {
			sizes[s.ShardID] = s.UncompressedSize
		}
		assert.Equal(t, map[int]int64{0: 600, 1: 0}, sizes, "the shards count v2's own files")
		assert.Contains(t, b.Recommendation, "A balance refuses this upload")
	})
}

// TestShardBalance_UnattributedNote names up to five of the keys whose
// upload a balance can't tell.
func TestShardBalance_UnattributedNote(t *testing.T) {
	assert.Empty(t, (&ShardBalance{}).UnattributedNote())
	one := (&ShardBalance{UnattributedEntries: 1, UnattributedKeys: []string{"k"}}).UnattributedNote()
	assert.True(t, strings.HasPrefix(one, "1 entry of the manifest names an object whose key names no upload under "+
		"its prefix (uploads/<id>/): k. "), one)
	keys := []string{"a", "b", "c", "d", "e", "f", "g"}
	many := (&ShardBalance{UnattributedEntries: 9, UnattributedKeys: keys}).UnattributedNote()
	assert.Contains(t, many, "9 entries of the manifest name objects whose keys name no upload")
	assert.Contains(t, many, ": a, b, c, d, e and 2 more. ")
	assert.Contains(t, many, "so it doesn't guess")
}

// TestRebalanceShards_ADirectUploadOfAReleaseBeforeV0310: a direct upload
// stores each file as its own object, which a release before v0.31.0 keyed
// <prefix>/<name>, under no upload. A balance moves chunk members, of which
// it has none, so its keys refuse nothing.
func TestRebalanceShards_ADirectUploadOfAReleaseBeforeV0310(t *testing.T) {
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "d1", Bucket: "b", Prefix: "p", ShardCount: 2,
		Shards: []manifest.ShardEntry{{ID: 0}, {ID: 1}},
		Files: []manifest.FileEntry{{Path: "/s/notes.txt", Size: 34, S3Key: "p/notes.txt", ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: "/s/data.bin", Size: 4096, S3Key: "p/data.bin", ObjectETag: "e", Mode: new(uint32(0o644))}}}
	require.True(t, m.IsDirectUpload())
	result, err := RebalanceShards(context.Background(), m, &RebalanceConfig{ImbalanceThreshold: 1.5, DryRun: true})
	require.NoError(t, err)
	assert.Empty(t, result.FilesReassigned)
}
