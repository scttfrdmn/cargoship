package manifest

import (
	"context"
	"testing"
	"time"
)

// buildChain3 builds a 3-version chunked dataset:
//
//	v1: fileA in chunk k1
//	v2: fileA modified → chunk k2 (supersedes k1)
//	v3: adds fileB → chunk k3
//
// v3's effective view references {k2, k3}; k1 is superseded (safe to prune).
func buildChain3() (v1, v2, v3 *Manifest, fetch ChainFetcher) {
	v1 = &Manifest{
		UploadID: "u1", DatasetID: "u1", VersionOrdinal: 1,
		Files:  []FileEntry{fileEntry("a", "k1", 1)},
		Chunks: []ChunkEntry{{S3Key: "k1"}},
	}
	v2 = &Manifest{
		UploadID: "u2", DatasetID: "u1", VersionOrdinal: 2, PreviousManifestID: "u1",
		Files:  []FileEntry{fileEntry("a", "k2", 2)},
		Chunks: []ChunkEntry{{S3Key: "k2"}},
	}
	v3 = &Manifest{
		UploadID: "u3", DatasetID: "u1", VersionOrdinal: 3, PreviousManifestID: "u2",
		Files:  []FileEntry{fileEntry("b", "k3", 3)},
		Chunks: []ChunkEntry{{S3Key: "k3"}},
	}
	fetch = chainFetch(map[string]*Manifest{"u1": v1, "u2": v2, "u3": v3})
	return
}

func TestPlanKeepLast(t *testing.T) {
	v1, v2, v3, fetch := buildChain3()
	all := []*Manifest{v2, v1, v3} // unsorted on purpose

	plan, err := PlanKeepLast(context.Background(), all, 1, fetch)
	if err != nil {
		t.Fatalf("PlanKeepLast: %v", err)
	}
	if len(plan.Keep) != 1 || plan.Keep[0].UploadID != "u3" {
		t.Fatalf("Keep = %v, want [u3]", ids(plan.Keep))
	}
	if len(plan.Prune) != 2 || plan.Prune[0].UploadID != "u2" || plan.Prune[1].UploadID != "u1" {
		t.Fatalf("Prune = %v, want [u2 u1]", ids(plan.Prune))
	}
	// HEAD (u3) chains through pruned ancestors → must be compacted.
	if len(plan.CompactIDs) != 1 || plan.CompactIDs[0] != "u3" {
		t.Errorf("CompactIDs = %v, want [u3]", plan.CompactIDs)
	}
	// u3's effective view references k2 (current fileA) and k3 (fileB); both kept.
	if !plan.KeepObjectKeys["k2"] || !plan.KeepObjectKeys["k3"] {
		t.Errorf("KeepObjectKeys must include k2,k3; got %v", plan.KeepObjectKeys)
	}
	// Only k1 (superseded fileA from v1) is prunable; k2/k3 are protected.
	prunable := plan.PrunableObjectKeys()
	if len(prunable) != 1 || prunable[0] != "k1" {
		t.Errorf("PrunableObjectKeys = %v, want [k1] (k2/k3 must survive)", prunable)
	}
}

func TestPlanKeepLast_KeepAll(t *testing.T) {
	v1, v2, v3, fetch := buildChain3()
	plan, err := PlanKeepLast(context.Background(), []*Manifest{v1, v2, v3}, 3, fetch)
	if err != nil {
		t.Fatalf("PlanKeepLast: %v", err)
	}
	if len(plan.Prune) != 0 || len(plan.CompactIDs) != 0 || len(plan.PrunableObjectKeys()) != 0 {
		t.Errorf("keep-all should prune nothing, got prune=%v compact=%v", ids(plan.Prune), plan.CompactIDs)
	}
}

func TestPlanKeepLast_Errors(t *testing.T) {
	v1, v2, v3, fetch := buildChain3()
	if _, err := PlanKeepLast(context.Background(), []*Manifest{v1, v2, v3}, 0, fetch); err == nil {
		t.Error("keep-last 0 should error")
	}
	// Mixed mode: make v2 direct (no chunks).
	v2.Chunks = nil
	if _, err := PlanKeepLast(context.Background(), []*Manifest{v1, v2, v3}, 1, fetch); err == nil {
		t.Error("mixed direct/chunked dataset should be refused")
	}
}

func ids(ms []*Manifest) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.UploadID
	}
	return out
}

// TestPlanKeepLast_ResolvesKeysAgainstPrefix pins #906 for prune: the stored keys
// are relative to the manifest's prefix, so the objects to delete (and to protect)
// are the resolved keys, not the raw ones. Raw keys named objects at the bucket
// root: prune missed the dataset's own objects and could delete someone else's.
func TestPlanKeepLast_ResolvesKeysAgainstPrefix(t *testing.T) {
	v1, v2, v3, _ := buildChain3()
	for _, m := range []*Manifest{v1, v2, v3} {
		m.Prefix, m.Bucket = "team/data", "bkt"
		for i := range m.Files {
			m.Files[i].S3Key = "uploads/" + m.UploadID + "/shard-0/chunk-0.tar.zst"
		}
		for i := range m.Chunks {
			m.Chunks[i].S3Key = "uploads/" + m.UploadID + "/shard-0/chunk-0.tar.zst"
		}
	}
	fetch := chainFetch(map[string]*Manifest{"u1": v1, "u2": v2, "u3": v3})

	plan, err := PlanKeepLast(context.Background(), []*Manifest{v1, v2, v3}, 1, fetch)
	if err != nil {
		t.Fatalf("PlanKeepLast: %v", err)
	}
	got := plan.PrunableObjectKeys()
	want := "team/data/uploads/u1/shard-0/chunk-0.tar.zst"
	if len(got) != 1 || got[0] != want {
		t.Fatalf("PrunableObjectKeys = %v, want [%s]", got, want)
	}
	if !plan.KeepObjectKeys["team/data/uploads/u2/shard-0/chunk-0.tar.zst"] ||
		!plan.KeepObjectKeys["team/data/uploads/u3/shard-0/chunk-0.tar.zst"] {
		t.Errorf("KeepObjectKeys must hold the resolved keys of u2 and u3; got %v", plan.KeepObjectKeys)
	}
}

// TestPlanKeepLast_ForkedDatasetCompactsEveryBranch pins #1019. v1←v2←v3, then
// v4a←v3 and v4b←v3 (two writers syncing from one parent). keep-last 2 keeps
// both v4s; compacting only the oldest kept version left the HEAD (v4b) chained
// to the pruned v3, and its restore failed on the deleted manifest.
func TestPlanKeepLast_ForkedDatasetCompactsEveryBranch(t *testing.T) {
	v1, v2, v3, _ := buildChain3()
	v4a := &Manifest{
		UploadID: "u4a", DatasetID: "u1", VersionOrdinal: 4, PreviousManifestID: "u3",
		CreatedAt: time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC),
		Files:     []FileEntry{fileEntry("c", "k4a", 4)},
		Chunks:    []ChunkEntry{{S3Key: "k4a"}},
	}
	v4b := &Manifest{
		UploadID: "u4b", DatasetID: "u1", VersionOrdinal: 4, PreviousManifestID: "u3",
		CreatedAt: time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		Files:     []FileEntry{fileEntry("d", "k4b", 5)},
		Chunks:    []ChunkEntry{{S3Key: "k4b"}},
	}
	fetch := chainFetch(map[string]*Manifest{"u1": v1, "u2": v2, "u3": v3, "u4a": v4a, "u4b": v4b})

	plan, err := PlanKeepLast(context.Background(), []*Manifest{v1, v2, v3, v4a, v4b}, 2, fetch)
	if err != nil {
		t.Fatalf("PlanKeepLast: %v", err)
	}
	if got := ids(plan.Keep); len(got) != 2 || got[0] != "u4b" || got[1] != "u4a" {
		t.Fatalf("Keep = %v, want [u4b u4a]", got)
	}
	if len(plan.CompactIDs) != 2 || plan.CompactIDs[0] != "u4b" || plan.CompactIDs[1] != "u4a" {
		t.Errorf("CompactIDs = %v, want [u4b u4a]: both kept versions chain through the pruned u3", plan.CompactIDs)
	}
	for _, k := range []string{"k2", "k3", "k4a", "k4b"} {
		if !plan.KeepObjectKeys[k] {
			t.Errorf("KeepObjectKeys lacks %s, which a kept branch references", k)
		}
	}

	// keep-last 3 adds v3: neither v4 needs compacting now, but v3 does.
	plan, err = PlanKeepLast(context.Background(), []*Manifest{v1, v2, v3, v4a, v4b}, 3, fetch)
	if err != nil {
		t.Fatalf("PlanKeepLast: %v", err)
	}
	if len(plan.CompactIDs) != 1 || plan.CompactIDs[0] != "u3" {
		t.Errorf("CompactIDs = %v, want [u3]: the v4s chain through the kept v3", plan.CompactIDs)
	}
}
