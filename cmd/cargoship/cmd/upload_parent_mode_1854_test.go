package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestIncrementalParentMode_UsesThePlansChain pins #1854's item 3. Since
// #1805 an `upload --incremental` plan compares the tree with prev's chain
// merged (plan.effective), but incrementalParentMode read that chain again
// when prev was a version of deletions only, to find the mode its merged
// files have. It uses the plan's now, and reads the chain only for a plan
// that compared with prev's own files.
func TestIncrementalParentMode_UsesThePlansChain(t *testing.T) {
	direct := &manifest.Manifest{UploadID: "v1", Files: []manifest.FileEntry{{Path: "a.txt", S3Key: "a.txt"}}}
	chunked := &manifest.Manifest{UploadID: "v1", TotalChunks: 1,
		Chunks: []manifest.ChunkEntry{{S3Key: "shard-0/c0"}}, Files: []manifest.FileEntry{{Path: "a.txt"}}}
	deletes := &manifest.Manifest{UploadID: "v2", PreviousManifestID: "v1", DeletedPaths: []string{"c.txt"}}
	tests := []struct {
		name      string
		plan      *incrementalPlan
		chain     *manifest.Manifest // what fetch returns for v1; nil fails
		want      string
		wantReads int
	}{
		{"a direct prev", &incrementalPlan{prev: direct}, direct, resume.TransferModeDirect, 0},
		{"a chunked prev", &incrementalPlan{prev: chunked}, chunked, resume.TransferModeChunked, 0},
		{"a prev of deletions, its chain merged in the plan", &incrementalPlan{prev: deletes, effective: direct},
			chunked, resume.TransferModeDirect, 0},
		{"a prev of deletions, its chunked chain merged in the plan", &incrementalPlan{prev: deletes, effective: chunked},
			direct, resume.TransferModeChunked, 0},
		{"a prev of deletions, compared with its own files", &incrementalPlan{prev: deletes},
			direct, resume.TransferModeDirect, 1},
		{"a prev of deletions whose chain can't be read", &incrementalPlan{prev: deletes}, nil, "", 1},
		{"no prev", &incrementalPlan{}, direct, "", 0},
		{"no plan", nil, direct, "", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reads := 0
			fetch := func(_ context.Context, id string) (*manifest.Manifest, error) {
				reads++
				if tt.chain == nil || id != "v1" {
					return nil, errors.New("not readable")
				}
				return tt.chain, nil
			}
			assert.Equal(t, tt.want, incrementalParentMode(context.Background(), tt.plan, fetch))
			assert.Equal(t, tt.wantReads, reads, "reads of the chain")
		})
	}
}
