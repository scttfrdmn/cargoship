package manifest

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestValidator_AnEmptyShardOfACompactedVersion pins the review of #2665,
// finding B. A version dataset prune compacted lists the chunks of the
// versions it merged, each with its own upload's shard ID (#1451), and its
// shards count its own chunks, as it copied them from its newest version
// and as a balance or a repair counts them (RecomputeShardStats, #2659). The
// validator counted every chunk by its shard ID, so a shard of the newest
// version that holds none of its chunks, where an older version had one
// with that ID, was "a shard with no chunks, though the manifest records
// data in it": every compacted version with such a shard warned.
func TestValidator_AnEmptyShardOfACompactedVersion(t *testing.T) {
	const warning = "Shard 1 has no chunks, though the manifest records data in it"
	v1 := chunkedVersion("v1", "", 4, "/s/a", "/s/b", "/s/c", "/s/d")
	v2 := chunkedVersion("v2", "v1", 2, "/s/e")
	for _, tc := range []struct {
		name  string
		after func(m *Manifest)
	}{
		{"as compacted", func(*Manifest) {}},
		{"after a balance or a repair", (*Manifest).RecomputeShardStats},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := MergeChain([]*Manifest{v2, v1})
			var merged bool
			for _, c := range m.Chunks {
				merged = merged || (c.ShardID == 1 && strings.HasPrefix(c.S3Key, "uploads/v1/"))
			}
			require.True(t, merged, "the test needs a chunk of v1 with shard ID 1")
			tc.after(m)
			require.Zero(t, m.Shards[1].ChunkCount, "v2 has no chunk in its shard 1")

			r := NewValidator(m).Validate()
			assert.True(t, r.Valid, "%v", r.Errors)
			for _, w := range r.Warnings {
				assert.NotContains(t, w.Message, warning)
			}
		})
	}

	t.Run("a single upload's shard still warns", func(t *testing.T) {
		m := chunkedVersion("v1", "", 2, "/s/a", "/s/b")
		m.Shards[1].ChunkCount = 0
		r := NewValidator(m).Validate()
		var warned bool
		for _, w := range r.Warnings {
			warned = warned || strings.Contains(w.Message, warning)
		}
		assert.True(t, warned, "its chunk in shard 1 is data the shard doesn't count")
	})

	// The review of #2665, round 6, finding 4: a chunk whose upload can't be
	// told is checked as the manifest's own (entryOwner), so a shard that
	// counts no chunk though one is in it still warns.
	t.Run("a shard of chunks whose upload can't be told still warns", func(t *testing.T) {
		m := MergeChain([]*Manifest{v2, v1})
		for i := range m.Chunks {
			c := &m.Chunks[i]
			if c.ShardID == 1 && strings.HasPrefix(c.S3Key, "uploads/v1/") {
				c.S3Key = "legacy/" + strings.TrimPrefix(c.S3Key, "uploads/")
			}
		}
		owners := NewEntryOwners(m)
		var unattributed bool
		for _, c := range m.Chunks {
			unattributed = unattributed || (c.ShardID == 1 && owners.Unattributed(c.S3Key))
		}
		require.True(t, unattributed, "the test needs a chunk in shard 1 whose upload can't be told")
		require.Zero(t, m.Shards[1].ChunkCount)
		r := NewValidator(m).Validate()
		var warned bool
		for _, w := range r.Warnings {
			warned = warned || strings.Contains(w.Message, warning)
		}
		assert.True(t, warned, "its chunk in shard 1 may be its own, which the shard doesn't count")
	})
}
