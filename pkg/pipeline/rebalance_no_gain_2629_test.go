package pipeline

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// gainManifest is a manifest whose shards hold files of sizes: sizes[i] are
// the sizes of shard i's files, each shard's in one chunk of its own.
func gainManifest(sizes [][]int64) *manifest.Manifest {
	m := &manifest.Manifest{UploadID: "u", ShardCount: len(sizes)}
	for id, files := range sizes {
		key := fmt.Sprintf("uploads/u/shard-%d/chunk-0.tar.zst", id)
		shard := manifest.ShardEntry{ID: id}
		if len(files) > 0 {
			m.Chunks = append(m.Chunks, manifest.ChunkEntry{ID: 0, ShardID: id, S3Key: key, FileCount: len(files)})
			shard.ChunkCount = 1
		}
		for i, size := range files {
			m.Files = append(m.Files, manifest.FileEntry{
				Path: fmt.Sprintf("s%d/f%03d", id, i), Size: size, ShardID: id, ChunkID: 0, S3Key: key,
			})
			shard.FileCount++
			shard.UncompressedSize += size
		}
		m.Shards = append(m.Shards, shard)
	}
	return m
}

// TestRebalanceShards_MovesNothingThatDoesntLowerTheImbalance pins #2629.
// When no underloaded shard's deficit fitted a file, createRebalancePlan
// moved it to any underloaded shard smaller than its source, and
// RebalanceShards carried out whatever the plan did. A one-file upload over
// four shards had its file moved to another shard, "4.00x → 4.00x", its
// chunk rewritten and the vacated one deleted, and every later run did it
// again; three shards of 10000, 1000 and 1000 bytes planned a move to
// "2.50x → 2.75x". A plan that doesn't lower the imbalance is nothing to move
// now, and nothing is read or written: the execution below has no S3 client,
// which it would need for anything.
func TestRebalanceShards_MovesNothingThatDoesntLowerTheImbalance(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sizes [][]int64
		ratio float64
	}{
		{"one file over four shards", [][]int64{{16 << 10}, nil, nil, nil}, 4.0},
		{"a move that leaves its target larger than its source was", [][]int64{{10000}, {1000}, {1000}}, 2.5},
	} {
		for _, dryRun := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, dry run %v", tc.name, dryRun), func(t *testing.T) {
				m := gainManifest(tc.sizes)
				files := append([]manifest.FileEntry(nil), m.Files...)
				res, err := RebalanceShards(t.Context(), m, &RebalanceConfig{ImbalanceThreshold: 2.0, DryRun: dryRun})
				if err != nil {
					t.Fatalf("RebalanceShards: %v", err)
				}
				if !res.Success || res.FilesReassigned != 0 || res.Plan != nil {
					t.Errorf("success %v, %d file(s) reassigned, plan %+v; want nothing to move",
						res.Success, res.FilesReassigned, res.Plan)
				}
				if len(res.NewChunkKeys) != 0 || len(res.ObsoleteChunkKeys) != 0 || len(res.ShardsAffected) != 0 {
					t.Errorf("new chunks %v, obsolete %v, shards affected %v; want none",
						res.NewChunkKeys, res.ObsoleteChunkKeys, res.ShardsAffected)
				}
				if res.InitialBalance.ImbalanceRatio != tc.ratio || res.FinalBalance.ImbalanceRatio != tc.ratio {
					t.Errorf("imbalance %.2fx → %.2fx, want %.2fx left as it is",
						res.InitialBalance.ImbalanceRatio, res.FinalBalance.ImbalanceRatio, tc.ratio)
				}
				want := fmt.Sprintf("No rebalancing possible - moving whole files can't lower the imbalance (%.2fx max/avg), "+
					"so nothing is moved", tc.ratio)
				if res.Recommendation != want {
					t.Errorf("recommendation %q, want %q", res.Recommendation, want)
				}
				if !reflect.DeepEqual(m.Files, files) {
					t.Errorf("files changed: %+v, were %+v", m.Files, files)
				}
			})
		}
	}
}

// TestAnalyzeShardBalance_DoesntRecommendARebalanceThatMovesNothing pins
// the #2629 analysis: balance without --execute recommended rebalancing an
// upload whose imbalance no move of a whole file lowers, such as a one-file
// upload over four shards.
func TestAnalyzeShardBalance_DoesntRecommendARebalanceThatMovesNothing(t *testing.T) {
	b, err := AnalyzeShardBalance(gainManifest([][]int64{{16 << 10}, nil, nil, nil}), 2.0)
	if err != nil {
		t.Fatal(err)
	}
	if b.IsBalanced {
		t.Error("a 4.00x imbalance is over the 2.00x threshold")
	}
	want := "Largest shard is 4.00x average (threshold: 2.00x), but moving whole files can't lower that, " +
		"so a rebalance would move nothing"
	if b.Recommendation != want {
		t.Errorf("recommendation %q, want %q", b.Recommendation, want)
	}

	// One a move lowers is still recommended.
	b, err = AnalyzeShardBalance(twoFileManifest(), 2.0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(b.Recommendation, "Rebalancing recommended: largest shard is 4.00x average") {
		t.Errorf("recommendation %q", b.Recommendation)
	}
}

// TestCreateRebalancePlan_FallbackLeavesItsTargetSmallerThanItsSource pins
// #2629's fallback in a plan that lowers the imbalance all the same. Shard 1's
// one 9000-byte file fitted no underloaded shard's deficit, so it went to
// shard 3, which shard 0's files had filled to 7000 bytes: 16000, the
// largest shard by far, and a 2.10x projection where leaving it gives 1.18x.
func TestCreateRebalancePlan_FallbackLeavesItsTargetSmallerThanItsSource(t *testing.T) {
	small := make([]int64, 20)
	for i := range small {
		small[i] = 1000
	}
	m := gainManifest([][]int64{small, {9000}, {1500}, nil})
	const threshold = 1.1
	b, err := AnalyzeShardBalance(m, threshold)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := createRebalancePlan(m, b, threshold)
	if err != nil {
		t.Fatal(err)
	}
	for _, mv := range plan.Moves {
		if mv.SourceShard == 1 {
			t.Errorf("shard 1's %d-byte file moved to shard %d", mv.File.Size, mv.TargetShard)
		}
	}
	if got := plan.TargetBalance.MaxSize; got != 9000 {
		t.Errorf("projected largest shard %d bytes (%.2fx), want 9000 (1.18x)", got, plan.TargetBalance.ImbalanceRatio)
	}
}
