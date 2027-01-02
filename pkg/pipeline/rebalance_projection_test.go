package pipeline

import (
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// twoFileManifest is two 16 KiB files in shard 0 of four, the rest empty: a
// 4.00x imbalance. The plan moves one file to shard 1 and the other to shard
// 2, which leaves 0, 16, 16 and 0 KiB, a 2.00x imbalance.
func twoFileManifest() *manifest.Manifest {
	const size = 16 << 10
	key := "uploads/u/shard-0/chunk-0.tar.zst"
	return &manifest.Manifest{
		UploadID: "u", ShardCount: 4,
		Shards: []manifest.ShardEntry{{ID: 0, FileCount: 2, UncompressedSize: 2 * size}, {ID: 1}, {ID: 2}, {ID: 3}},
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: key}},
		Files: []manifest.FileEntry{
			{Path: "a", Size: size, ShardID: 0, ChunkID: 0, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: "b", Size: size, ShardID: 0, ChunkID: 0, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))},
		},
	}
}

// TestRebalanceShards_DryRunProjectsTheBalance pins #1571: the dry run's
// projected balance copied the initial one and replaced only the per-shard
// stats, so its imbalance ratio, sizes and verdict never changed: "Projected
// imbalance: 4.00x → 4.00x" for a rebalance that ends at 2.00x.
func TestRebalanceShards_DryRunProjectsTheBalance(t *testing.T) {
	res, err := RebalanceShards(t.Context(), twoFileManifest(), &RebalanceConfig{ImbalanceThreshold: 2.0, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Plan == nil || len(res.Plan.Moves) != 2 {
		t.Fatalf("plan = %+v, want both files moved", res.Plan)
	}
	got := res.Plan.TargetBalance
	if got.ImbalanceRatio != 2.0 || got.SizeVariance != 2.0 {
		t.Errorf("projected imbalance = %.2fx (variance %.2f), want 2.00x", got.ImbalanceRatio, got.SizeVariance)
	}
	if got.MaxSize != 16<<10 || got.MinSize != 0 || got.TotalSize != 32<<10 {
		t.Errorf("projected max %d, min %d, total %d; want 16384, 0, 32768", got.MaxSize, got.MinSize, got.TotalSize)
	}
	if !got.IsBalanced {
		t.Error("a 2.00x projection is within the 2.00x threshold")
	}
	if !strings.Contains(got.Recommendation, "well-balanced") {
		t.Errorf("projected recommendation %q", got.Recommendation)
	}
	files := map[int]int64{}
	for _, s := range got.ShardStats {
		files[s.ShardID] = s.FileCount
	}
	if files[0] != 0 || files[1]+files[2]+files[3] != 2 {
		t.Errorf("projected file counts %v, want shard 0 empty and both files elsewhere", files)
	}
	if res.FinalBalance.ImbalanceRatio != 2.0 {
		t.Errorf("dry run's final balance = %.2fx, want the projection", res.FinalBalance.ImbalanceRatio)
	}
	if !strings.Contains(res.Recommendation, "Projected imbalance: 4.00x → 2.00x") {
		t.Errorf("recommendation %q", res.Recommendation)
	}
}

// TestRebalanceShards_DryRunCountsSourceAndTargetShards pins #1571: the dry
// run said "from N overloaded shards to N underloaded" with N half the shards
// the moves touch, for both: one source and two targets read "from 1 ... to 1".
func TestRebalanceShards_DryRunCountsSourceAndTargetShards(t *testing.T) {
	res, err := RebalanceShards(t.Context(), twoFileManifest(), &RebalanceConfig{ImbalanceThreshold: 2.0, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := "from 1 overloaded shard(s) to 2 underloaded shard(s)"; !strings.Contains(res.Recommendation, want) {
		t.Errorf("recommendation %q doesn't say %q", res.Recommendation, want)
	}
}
