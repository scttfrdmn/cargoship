//go:build integration

package cmd

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestBalanceDryRun_ProjectsWhatExecuteDoes pins #1571: --dry-run's
// "Projected imbalance" was the initial ratio again, whatever the plan did.
// It is now the ratio --execute ends at.
func TestBalanceDryRun_ProjectsWhatExecuteDoes(t *testing.T) {
	for _, tc := range []struct {
		name          string
		files, shards int
	}{
		{"every file moved", 2, 4},
		{"part of a chunk moved", 300, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			prefix, id := balanceUpload(t, e, "projection", tc.files, 16*1024, tc.shards, "STANDARD")
			m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			dry, err := pipeline.RebalanceShards(ctx, m, &pipeline.RebalanceConfig{ImbalanceThreshold: 2.0, DryRun: true})
			require.NoError(t, err)
			require.NotNil(t, dry.Plan, "the upload must be imbalanced")

			out, err := e.balance(t, prefix, id, nil, "--dry-run")
			require.NoError(t, err, out)
			_, err = e.balance(t, prefix, id, nil, "--execute")
			require.NoError(t, err)

			got, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			final, err := pipeline.AnalyzeShardBalance(got, 2.0)
			require.NoError(t, err)
			assert.InDelta(t, final.ImbalanceRatio, dry.Plan.TargetBalance.ImbalanceRatio, 1e-9,
				"projected %.2fx, --execute ended at %.2fx", dry.Plan.TargetBalance.ImbalanceRatio, final.ImbalanceRatio)
			assert.Contains(t, out, fmt.Sprintf("Projected imbalance: %.2fx → %.2fx", dry.InitialBalance.ImbalanceRatio, final.ImbalanceRatio))
		})
	}
}
