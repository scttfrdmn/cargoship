package pipeline

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// originsOf returns each file of m's RebalancedFrom, by path.
func originsOf(m *manifest.Manifest) map[string]string {
	out := map[string]string{}
	for _, f := range m.Files {
		out[f.Path] = f.RebalancedFrom
	}
	return out
}

// rebalanceAgain moves every file of m to shard 0, reading the chunks the
// last run stored.
func rebalanceAgain(t *testing.T, m *manifest.Manifest, store *chunkStore) {
	t.Helper()
	for k, v := range store.put {
		store.objects[k] = v
	}
	store.put = map[string][]byte{}
	plan := &RebalancePlan{}
	for _, f := range m.Files {
		plan.Moves = append(plan.Moves, FileMove{File: f, SourceShard: f.ShardID, TargetShard: 0, SourceChunk: f.ChunkID,
			TargetChunk: -1})
	}
	config := &RebalanceConfig{S3Client: store.client(t), Bucket: "b", Prefix: "p", UploadID: m.UploadID, CompressionType: "none"}
	require.NoError(t, executeRebalancing(context.Background(), m, plan, &RebalanceResult{}, config, ""))
}

// TestExecuteRebalancing_RecordsEachMovedFilesOrigin pins #1940's
// provenance: a file balance moves records the key of the chunk it was read
// from, as the manifest recorded it, here two versions' chunks of a
// compacted manifest. The format version and required features are as
// they were.
func TestExecuteRebalancing_RecordsEachMovedFilesOrigin(t *testing.T) {
	m, store, _ := compactedPair(t)
	version, required := m.Version, m.RequiredFeatures
	config := &RebalanceConfig{S3Client: store.client(t), Bucket: "b", Prefix: "p", UploadID: "v2", CompressionType: "none"}

	require.NoError(t, executeRebalancing(context.Background(), m, movesOf(m), &RebalanceResult{}, config, ""))
	assert.Equal(t, map[string]string{"a.txt": "uploads/v2/shard-0/chunk-0.tar", "c.txt": "uploads/v1/shard-0/chunk-0.tar"},
		originsOf(m))
	for _, f := range m.Files {
		assert.True(t, manifest.IsRebalanceChunkKey(f.S3Key), "%s is in a rebalance chunk: %s", f.Path, f.S3Key)
	}
	assert.Equal(t, version, m.Version)
	assert.Equal(t, required, m.RequiredFeatures)
	assert.Nil(t, m.RebalanceCheck, "a balance marks nothing as checked")
}

// TestExecuteRebalancing_KeepsTheOriginThroughLaterBalances pins that the
// origin is the chunk the upload or the compaction named, however many
// balances moved the file since: a second balance reads it from the first's
// chunk and keeps the first's record.
func TestExecuteRebalancing_KeepsTheOriginThroughLaterBalances(t *testing.T) {
	m, store, want := compactedPair(t)
	config := &RebalanceConfig{S3Client: store.client(t), Bucket: "b", Prefix: "p", UploadID: "v2", CompressionType: "none"}
	require.NoError(t, executeRebalancing(context.Background(), m, movesOf(m), &RebalanceResult{}, config, ""))

	rebalanceAgain(t, m, store)
	assert.Equal(t, map[string]string{"a.txt": "uploads/v2/shard-0/chunk-0.tar", "c.txt": "uploads/v1/shard-0/chunk-0.tar"},
		originsOf(m))
	for key, body := range store.put {
		assert.Equal(t, want, untar(t, body), "the second balance's chunk %s holds each file", key)
	}
}

// TestExecuteRebalancing_LeavesAnUnrecordedMoveUnrecorded pins the other
// half: a file in a rebalance chunk that records no origin, as a balance
// before v0.52.0 left it, may hold another version's bytes (#1930), so a
// balance that moves it again doesn't record the chunk it read as its
// origin. It stays one a check must vouch for (#1940).
func TestExecuteRebalancing_LeavesAnUnrecordedMoveUnrecorded(t *testing.T) {
	m, store, _ := compactedPair(t)
	config := &RebalanceConfig{S3Client: store.client(t), Bucket: "b", Prefix: "p", UploadID: "v2", CompressionType: "none"}
	require.NoError(t, executeRebalancing(context.Background(), m, movesOf(m), &RebalanceResult{}, config, ""))
	for i := range m.Files {
		m.Files[i].RebalancedFrom = "" // as a balance before v0.52.0 left them
	}

	rebalanceAgain(t, m, store)
	assert.Equal(t, map[string]string{"a.txt": "", "c.txt": ""}, originsOf(m))
}
