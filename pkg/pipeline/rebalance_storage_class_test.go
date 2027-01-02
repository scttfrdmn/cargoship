package pipeline

import (
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRebalanceStorageClass pins #1531: a rebalance writes its new chunks in
// the one class its source chunks are in, and refuses chunks that must be
// restored before they can be read, and chunks in more than one class.
func TestRebalanceStorageClass(t *testing.T) {
	chunk := func(class types.StorageClass) SourceChunk {
		return SourceChunk{Key: "k-" + string(class), Class: class}
	}
	tierChunk := func(status types.ArchiveStatus) SourceChunk {
		return SourceChunk{Key: "k-it", Class: types.StorageClassIntelligentTiering, ArchiveStatus: status}
	}
	restored := chunk(types.StorageClassGlacier)
	restored.Restored = true

	tests := []struct {
		name      string
		sources   []SourceChunk
		want      types.StorageClass
		wantInErr []string // a *RefusalError holding each
	}{
		{"nothing to read", nil, types.StorageClassStandard, nil},
		{"STANDARD", []SourceChunk{chunk(types.StorageClassStandard), chunk(types.StorageClassStandard)}, types.StorageClassStandard, nil},
		{"STANDARD_IA", []SourceChunk{chunk(types.StorageClassStandardIa)}, types.StorageClassStandardIa, nil},
		{"GLACIER_IR reads like any class", []SourceChunk{chunk(types.StorageClassGlacierIr)}, types.StorageClassGlacierIr, nil},
		{"INTELLIGENT_TIERING, frequent tier", []SourceChunk{tierChunk("")}, types.StorageClassIntelligentTiering, nil},
		{"GLACIER, restored", []SourceChunk{restored}, types.StorageClassGlacier, nil},
		{"GLACIER", []SourceChunk{chunk(types.StorageClassGlacier)}, "", []string{"restore", "GLACIER", "k-GLACIER"}},
		{"DEEP_ARCHIVE", []SourceChunk{chunk(types.StorageClassDeepArchive)}, "", []string{"restore", "DEEP_ARCHIVE"}},
		{"Archive Access tier", []SourceChunk{tierChunk(types.ArchiveStatusArchiveAccess)}, "",
			[]string{"restore", "INTELLIGENT_TIERING's Archive Access tier"}},
		{"Deep Archive Access tier", []SourceChunk{tierChunk(types.ArchiveStatusDeepArchiveAccess)}, "",
			[]string{"restore", "INTELLIGENT_TIERING's Deep Archive Access tier"}},
		{"one archived among readable ones",
			[]SourceChunk{chunk(types.StorageClassGlacier), restored, restored}, "", []string{"1 of the 3 chunk(s)"}},
		{"more than one class",
			[]SourceChunk{chunk(types.StorageClassStandard), chunk(types.StorageClassStandardIa), chunk(types.StorageClassStandardIa)}, "",
			[]string{"more than one storage class (STANDARD: 1, STANDARD_IA: 2)", "--auto-tier"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RebalanceStorageClass(tt.sources)
			if tt.wantInErr == nil {
				if err != nil || got != tt.want {
					t.Fatalf("RebalanceStorageClass = %q, %v; want %q", got, err, tt.want)
				}
				return
			}
			var refused *RefusalError
			if !errors.As(err, &refused) {
				t.Fatalf("RebalanceStorageClass = %q, %v; want a *RefusalError", got, err)
			}
			if !strings.HasPrefix(err.Error(), "refusing to rebalance: ") {
				t.Errorf("error %q doesn't say it refuses", err)
			}
			for _, s := range tt.wantInErr {
				if !strings.Contains(refused.Reason, s) {
					t.Errorf("reason %q doesn't contain %q", refused.Reason, s)
				}
			}
		})
	}
}

// imbalancedManifest is two 8 GiB files in shard 0 of four, the others 2 GiB
// each: imbalanced at 2.0 (2.91x). The plan moves one file, to one shard,
// which leaves 1.82x. #2629: it was one file in shard 0 and the rest empty,
// whose only move leaves the imbalance as it is, which is nothing to move.
func imbalancedManifest() *manifest.Manifest {
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	return &manifest.Manifest{
		UploadID: "u", ShardCount: 4,
		Shards: []manifest.ShardEntry{{ID: 0, FileCount: 2, UncompressedSize: 16 << 30},
			{ID: 1, UncompressedSize: 2 << 30}, {ID: 2, UncompressedSize: 2 << 30}, {ID: 3, UncompressedSize: 2 << 30}},
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: key}},
		Files:  []manifest.FileEntry{{Path: "big", Size: 8 << 30, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "big2", Size: 8 << 30, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}},
	}
}

// TestRebalanceShards_ExecuteNeedsAClient: execution inspects the source
// chunks before anything else, which needs S3.
func TestRebalanceShards_ExecuteNeedsAClient(t *testing.T) {
	m := imbalancedManifest()
	if _, err := RebalanceShards(t.Context(), m, &RebalanceConfig{ImbalanceThreshold: 2.0}); err == nil ||
		!strings.Contains(err.Error(), "S3 client required") {
		t.Errorf("err = %v, want the missing client named", err)
	}
}

// TestInspectSourceChunks_NoMoves: a plan that moves nothing reads nothing.
func TestInspectSourceChunks_NoMoves(t *testing.T) {
	for _, plan := range []*RebalancePlan{nil, {}} {
		got, err := InspectSourceChunks(t.Context(), nil, "b", imbalancedManifest(), plan)
		if err != nil || got != nil {
			t.Errorf("InspectSourceChunks(%v) = %v, %v; want nothing", plan, got, err)
		}
	}
}
