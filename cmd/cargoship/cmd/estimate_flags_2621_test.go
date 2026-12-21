package cmd

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/costs"
	"github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// TestEstimate_MaxPrefixesCapsTheRecommendation pins #2621 item 1:
// --max-prefixes was validated and set as ParallelConfig.MaxPrefixes, which
// OptimizePrefixDistribution never reads, so a 12 GiB tree was recommended 4
// prefixes with --max-prefixes 1.
func TestEstimate_MaxPrefixesCapsTheRecommendation(t *testing.T) {
	prev := estimateMaxPrefixes
	t.Cleanup(func() { estimateMaxPrefixes = prev })
	tree := []s3.Archive{{Key: "a", Size: 6 << 30}, {Key: "b", Size: 6 << 30}} // 12 GiB: 4 prefixes
	for _, tc := range []struct {
		max, prefixes, concurrency int
	}{
		{0, 4, 12}, // no cap
		{1, 1, 3},
		{2, 2, 6},
		{4, 4, 12},
		{8, 4, 12}, // a cap above the recommendation leaves it
	} {
		estimateMaxPrefixes = tc.max
		opt := generateParallelOptimization(tree)
		require.NotNil(t, opt)
		assert.Equal(t, tc.prefixes, opt.RecommendedPrefixes, "--max-prefixes %d", tc.max)
		assert.Equal(t, tc.concurrency, opt.RecommendedConcurrency, "--max-prefixes %d", tc.max)
	}
}

// TestEstimate_JSONLeavesOutRecommendationsWhenAsked pins #2621 item 2:
// --show-recommendations=false gated only the table, so the JSON still held
// them.
func TestEstimate_JSONLeavesOutRecommendationsWhenAsked(t *testing.T) {
	prev := showRecommendations
	t.Cleanup(func() { showRecommendations = prev })
	rec := costs.Recommendation{Type: "storage_class", Description: "cargoship-test: use INTELLIGENT_TIERING",
		EstimatedSavings: 1, Confidence: 0.8, Impact: "medium"}
	for _, show := range []bool{true, false} {
		showRecommendations = show
		estimate := &costs.CostEstimate{Recommendations: []costs.Recommendation{rec}}
		out := captureStdout(t, func() { require.NoError(t, outputJSON(estimate, nil, nil, nil)) })
		var doc struct {
			CostEstimate struct {
				Recommendations []costs.Recommendation `json:"recommendations"`
			} `json:"cost_estimate"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &doc), out)
		if show {
			assert.Equal(t, []costs.Recommendation{rec}, doc.CostEstimate.Recommendations)
		} else {
			assert.NotNil(t, doc.CostEstimate.Recommendations, "an empty list, not null:\n%s", out)
			assert.Empty(t, doc.CostEstimate.Recommendations, "--show-recommendations=false:\n%s", out)
			assert.Contains(t, out, `"recommendations": []`)
		}
		assert.Len(t, estimate.Recommendations, 1, "the caller's estimate keeps them")
	}
}
