package cmd

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestGlacierPreflight_LeavesOutAChunkWhoseReadIsRefused pins #2148 in the
// pre-flight restore and browse take: a chunk the restorer's Refuse refuses,
// as chunkRestorer has the read guard judge it, is named, and left out of
// the plan's keys, the estimate and the cost cap, so nothing is requested
// for it. In a dry run it is named as one that wouldn't be.
func TestGlacierPreflight_LeavesOutAChunkWhoseReadIsRefused(t *testing.T) {
	m := &manifest.Manifest{Version: manifest.ManifestVersion, Bucket: "b", SourcePath: "/src",
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "c0.tar.zst"}, {ID: 1, S3Key: "c1.tar.zst"}, {ID: 2, S3Key: "c2.tar.zst"}},
		Files: []manifest.FileEntry{
			{Path: "/src/a.txt", Size: 1, ChunkID: 0, S3Key: "c0.tar.zst"},
			{Path: "/src/b.txt", Size: 1, ChunkID: 1, S3Key: "c1.tar.zst"},
			{Path: "/src/c.txt", Size: 1, ChunkID: 2, S3Key: "c2.tar.zst"},
		}}
	se := manifest.NewSelectiveExtractor(m, nil, 0).SetFlatten(false)
	targets := []string{"/src/a.txt", "/src/b.txt", "/src/c.txt"}
	refusal := fmt.Errorf("upload u's plaintext manifest is not trusted: %w", manifest.ErrManifestDowngrade)
	for _, dryRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("dry run %v", dryRun), func(t *testing.T) {
			ctx := context.Background()
			client := &retrievalsS3{}
			gr := s3pkg.NewGlacierRestorer(client, 0)
			var asked []string
			gr.Refuse = func(_ context.Context, o s3pkg.GlacierObjectInfo) error {
				asked = append(asked, o.Key)
				if o.Key == "c1.tar.zst" {
					return refusal
				}
				return nil
			}
			whole, err := s3pkg.NewGlacierRestorer(&retrievalsS3{}, 0).Check(ctx, "b", []string{"c0.tar.zst", "c2.tar.zst"},
				s3pkg.RestoreTierStandard)
			require.NoError(t, err)
			// A cap the three chunks' retrieval would exceed, and the two others' doesn't.
			limit := whole.EstimatedCostUSD * 1.25
			var out bytes.Buffer
			plan, err := glacierPreflight(ctx, &out, gr, "b", restoreRun{se: se, targets: targets, destDir: t.TempDir(),
				dryRun: dryRun}, s3pkg.RestoreTierStandard, limit)
			require.NoError(t, err, "the refused chunk isn't counted against --max-restore-cost:\n%s", out.String())
			assert.Equal(t, []string{"c0.tar.zst", "c1.tar.zst", "c2.tar.zst"}, asked, "each archived chunk is judged")
			assert.Equal(t, []string{"c0.tar.zst", "c2.tar.zst"}, plan.keys, "the refused chunk isn't the restore's")
			assert.Equal(t, []string{"c1.tar.zst"}, plan.report.RefusedKeys())
			assert.InDelta(t, whole.EstimatedCostUSD, plan.report.EstimatedCostUSD, 1e-12, "nor priced")
			verb := "aren't retrieved"
			if dryRun {
				verb = "wouldn't be retrieved"
			}
			assert.Contains(t, out.String(), "1 archived object(s) "+verb+", as a read of each would be refused")
			assert.Contains(t, out.String(), "     c1.tar.zst\n")
			assert.Contains(t, out.String(), refusal.Error(), "and why")
			assert.Contains(t, out.String(), "--trust-plaintext-manifest", "and the way past")
			if dryRun {
				return
			}
			require.NoError(t, requestGlacierRestores(ctx, gr, "b", plan.report, s3pkg.RestoreTierStandard))
			assert.Equal(t, []string{"c0.tar.zst", "c2.tar.zst"}, client.requested, "nothing is requested for it")
		})
	}

	t.Run("a chunk the guard trusts is retrieved", func(t *testing.T) {
		client := &retrievalsS3{}
		gr := s3pkg.NewGlacierRestorer(client, 0)
		gr.Refuse = func(context.Context, s3pkg.GlacierObjectInfo) error { return nil }
		var out bytes.Buffer
		plan, err := glacierPreflight(context.Background(), &out, gr, "b", restoreRun{se: se, targets: targets,
			destDir: t.TempDir()}, s3pkg.RestoreTierStandard, 0)
		require.NoError(t, err)
		assert.Len(t, plan.keys, 3)
		assert.Empty(t, plan.report.Refused)
		assert.NotContains(t, out.String(), "archived object(s)")
	})
}
