package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestStrandedInterrupted: which interrupted uploads a prune strands (#1714).
// A prune keeps v3 and v2 and removes v1, so an interrupted upload strands
// when its chain reaches v1 before a kept version, or it names an object the
// prune deletes.
func TestStrandedInterrupted(t *testing.T) {
	version := func(id, parent string, ord int) *manifest.Manifest {
		return &manifest.Manifest{UploadID: id, PreviousManifestID: parent, VersionOrdinal: ord}
	}
	v1, v2, v3 := version("v1", "", 1), version("v2", "v1", 2), version("v3", "v2", 3)
	other := version("o1", "", 1) // another dataset's version
	plan := &manifest.PrunePlan{Keep: []*manifest.Manifest{v3, v2}, Prune: []*manifest.Manifest{v1}}
	all := []*manifest.Manifest{v1, v2, v3, other}
	const prunedKey = "p/uploads/v1/shard-0/chunk-0.tar.zst"

	tests := []struct {
		name     string
		partials []*manifest.Manifest
		want     []strandedUpload
	}{
		{"on the pruned version", []*manifest.Manifest{version("i1", "v1", 2)},
			[]strandedUpload{{"i1", "builds on v1(v1), which this prune removes"}}},
		{"on a kept version", []*manifest.Manifest{version("i1", "v2", 3)}, nil},
		{"on the head", []*manifest.Manifest{version("i1", "v3", 4)}, nil},
		{"through another interrupted upload", []*manifest.Manifest{version("i1", "i2", 3), version("i2", "v1", 2)},
			[]strandedUpload{
				{"i1", "builds on v1(v1), which this prune removes"},
				{"i2", "builds on v1(v1), which this prune removes"},
			}},
		{"on another dataset", []*manifest.Manifest{version("i1", "o1", 2)}, nil},
		{"on a version not listed", []*manifest.Manifest{version("i1", "gone", 2)}, nil},
		{"a first version", []*manifest.Manifest{version("i1", "", 1)}, nil},
		{"in a cycle", []*manifest.Manifest{version("i1", "i2", 2), version("i2", "i1", 2)}, nil},
		{"naming a pruned object", []*manifest.Manifest{{UploadID: "i1", Prefix: "p",
			Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "uploads/v1/shard-0/chunk-0.tar.zst"}}}},
			[]strandedUpload{{"i1", "names objects this prune deletes"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, strandedInterrupted(plan, all, tc.partials, "p", []string{prunedKey}))
		})
	}
}
