package pipeline

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// misbalancedPair is compactedPair as a balance of a release before v0.52.0
// left it (#1930), with no per-file checksums: a.txt names that balance's
// chunk, which holds a.txt as v1 stored it, of the size of v2's, and records
// no origin. c.txt is in v1's chunk.
func misbalancedPair(t *testing.T) (*manifest.Manifest, *chunkStore) {
	t.Helper()
	m, store, _ := compactedPair(t)
	const old = "uploads/v2/shard-0/chunk-rebalance-5.tar"
	store.objects["p/"+old] = tarOf(t, map[string]string{"a.txt": "cargoship-test 1930 a as v1 stored it\n"})
	store.marks = map[string]string{}
	m.ChecksumAlgorithm = ""
	for i := range m.Files {
		m.Files[i].Checksum = ""
	}
	m.Chunks[1] = manifest.ChunkEntry{ID: 5, ShardID: 0, S3Key: old, FileCount: 1, FilePaths: []string{"a.txt"}}
	m.Files[0].S3Key, m.Files[0].ChunkID = old, 5
	return m, store
}

// TestExecuteRebalancing_MarksAChunkOnlyWhenEachFileRecordsItsOrigin pins
// the #1995 review's F1. A balance doesn't record the origin of a file it
// moves out of a rebalance chunk that records none, as one before v0.52.0
// left it (#1966): that file may hold another version's bytes (#1930), and
// only a content check can vouch for it. Every chunk the balance stored was
// marked cargoship-rebalance: by-key all the same, so a v0.52.0 balance of
// such a file stored the wrong bytes in a chunk that vouched for them, which
// a check would then clear unread. A chunk holding such a file is stored
// unmarked. No marked chunk holds an entry without an origin.
func TestExecuteRebalancing_MarksAChunkOnlyWhenEachFileRecordsItsOrigin(t *testing.T) {
	for _, tc := range []struct {
		name   string
		moves  func(m *manifest.Manifest) *RebalancePlan
		setup  func(m *manifest.Manifest, s *chunkStore)
		marked bool
	}{
		{name: "a file moved out of a rebalance chunk with no origin", moves: movesOf},
		// #1995 review round 2: and read first. The file with no origin
		// was always the last moved into the chunk (its source key sorts
		// after v1's), so a mark taken from the last file alone passed.
		{name: "a file moved out of a rebalance chunk with no origin, read first", moves: movesOf,
			setup: func(m *manifest.Manifest, s *chunkStore) {
				const first = "uploads/v0/shard-0/chunk-rebalance-5.tar" // a merged member's, before v1's
				s.objects["p/"+first] = s.objects["p/"+m.Files[0].S3Key]
				delete(s.objects, "p/"+m.Files[0].S3Key)
				m.Chunks[1].S3Key, m.Files[0].S3Key = first, first
			}},
		{name: "only a file of the upload's own chunk", marked: true, moves: func(m *manifest.Manifest) *RebalancePlan {
			plan := movesOf(m)
			plan.Moves = plan.Moves[1:] // c.txt
			return plan
		}},
		{name: "a file moved out of a rebalance chunk that records its origin", marked: true, moves: movesOf,
			setup: func(m *manifest.Manifest, _ *chunkStore) {
				m.Files[0].RebalancedFrom = "uploads/v2/shard-0/chunk-0.tar"
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, store := misbalancedPair(t)
			if tc.setup != nil {
				tc.setup(m, store)
			}
			config := &RebalanceConfig{S3Client: store.client(t), Bucket: "b", Prefix: "p", UploadID: "v2", CompressionType: "none"}

			require.NoError(t, executeRebalancing(context.Background(), m, tc.moves(m), &RebalanceResult{}, config, ""))
			require.Len(t, store.marks, 1, "one new chunk, for shard 1")
			for key, mark := range store.marks {
				if tc.marked {
					assert.Equal(t, manifest.RebalanceChunkByKey, mark, key)
				} else {
					assert.Empty(t, mark, "%s holds a file with no origin", key)
				}
			}
			for _, f := range m.Files {
				key := manifest.ResolveObjectKey(m.Prefix, m.Bucket, f.S3Key)
				if mark, stored := store.marks[key]; stored && mark != "" {
					assert.NotEmpty(t, f.RebalancedFrom, "%s is in the marked chunk %s, and records no origin", f.Path, key)
				}
			}
		})
	}
}
