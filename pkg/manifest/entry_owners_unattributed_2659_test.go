package manifest

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unattributedKeys gives each entry of m that upload id stored a key outside
// the uploads/<id>/ of any upload: legacy/<id>/<rest>, as a layout this
// release doesn't attribute to an upload names an object.
func unattributedKeys(m *Manifest, id string) {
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

// TestEntryOwners_OwnIsOnlyAnEntryItsKeyNamesTheUploadOf pins the review of
// #2665, finding A. An entry whose key names no upload under the manifest's
// prefix, an empty one or one in a layout EntryOwners doesn't recognize, was
// taken to be the manifest's own, so a balance counted and moved it as its
// own, and deleted the chunk it vacated, which can be another upload's
// (#2659). Own is true only of an entry whose key names the manifest's own
// upload; the validator still checks one it can't tell as the manifest's.
func TestEntryOwners_OwnIsOnlyAnEntryItsKeyNamesTheUploadOf(t *testing.T) {
	// A version dataset prune compacted.
	m := compactedAs(chunkedVersion("v2", "v1", 2, "/s/a"))
	owners := NewEntryOwners(m)
	for _, tc := range []struct {
		key string
		own bool
	}{
		{"uploads/v2/shard-0/chunk-0.tar.zst", true},
		{"uploads/v1/shard-0/chunk-0.tar.zst", false},
		{"", false},
		{"legacy/v2/shard-0/chunk-0.tar.zst", false},
		{"notes.txt", false}, // a direct file a release before v0.31.0 stored at <prefix>/<name>
	} {
		assert.Equal(t, tc.own, owners.Own(tc.key), "Own(%q)", tc.key)
	}

	t.Run("the validator checks one it can't tell", func(t *testing.T) {
		m := chunkedVersion("v1", "", 2, "/s/a", "/s/b")
		unattributedKeys(m, "v1")
		m.Chunks[1].ShardID = 7
		r := NewValidator(m).Validate()
		assert.False(t, r.Valid, "a chunk in shard 7 of 2 is out of range, whatever its key")
	})
}

// TestRecomputeShardStats_CountsNoEntryWhoseUploadItCantTell: of a version
// dataset prune compacted, an entry of a version it merged whose key names
// no upload counted in the shard of the newest version with its shard ID,
// as one of that version's own (the review of #2665, finding A).
func TestRecomputeShardStats_CountsNoEntryWhoseUploadItCantTell(t *testing.T) {
	v1 := chunkedVersion("v1", "", 4, "/s/a", "/s/b", "/s/c", "/s/d")
	v2 := chunkedVersion("v2", "v1", 2, "/s/a", "/s/e")
	m := MergeChain([]*Manifest{v2, v1})
	unattributedKeys(m, "v1")
	var legacy int
	for _, f := range m.Files {
		if strings.HasPrefix(f.S3Key, "legacy/v1/") && f.ShardID < m.ShardCount {
			legacy++
		}
	}
	require.Positive(t, legacy, "the test needs a file of v1 with one of v2's shard IDs")

	m.RecomputeShardStats()

	for _, s := range m.Shards {
		key := fmt.Sprintf("uploads/v2/shard-%d/chunk-0.tar.zst", s.ID)
		assert.Equal(t, int64(1), s.FileCount, "shard %d's files", s.ID)
		assert.Equal(t, int64(10), s.UncompressedSize, "shard %d's size", s.ID)
		assert.Equal(t, 1, s.ChunkCount, "shard %d's chunks", s.ID)
		assert.Equal(t, []string{key}, s.ChunkKeys, "shard %d's chunk keys", s.ID)
	}
}

// compactedAs makes m what dataset prune's compaction stores of a version
// (asCompaction): a full version that builds on nothing, of a dataset, at
// the ordinal of the version it compacted.
func compactedAs(m *Manifest) *Manifest {
	m.PreviousManifestID, m.SyncType = "", SyncTypeFull
	if m.DatasetID == "" {
		m.DatasetID = "d"
	}
	if m.VersionOrdinal < 2 {
		m.VersionOrdinal = 2
	}
	return m
}
