package cost

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestEstimateWithComparison_SaysOverOnlyOfOver pins #2576: the
// comparison's "saves >75%" (50, 25) recommendations are for over the share
// by more than its last bits, as the costs package's are since #2556. The
// first year's cost and saving are each 12 months and the upload, worked in
// floating point, so a saving of exactly 75% read 75.000000000000014%.
func TestEstimateWithComparison_SaysOverOnlyOfOver(t *testing.T) {
	t.Run("exactly 75%", func(t *testing.T) {
		// 1 GiB in STANDARD at $0.0001 a GB-month and PUTs at $0.005 a
		// thousand: 1,000 files' upload is $0.005, 70 chunks' $0.00035, and
		// the first year's saving of $0.00465 is 75% of $0.0062.
		pm := fallbackPricingManager(t)
		pm.setCachedPrice(storageCacheKey(config.StorageClassStandard, "us-east-1"), 0.0001, "fallback")
		pm.setCachedPrice(requestCacheKey("PUT", config.StorageClassStandard, "us-east-1"), 0.005, "fallback")
		cmp, err := pm.EstimateWithComparison(context.Background(), 1000, 1, config.StorageClassStandard, "us-east-1", 70)
		require.NoError(t, err)
		require.InDelta(t, 75, cmp.SavingsBreakdown.SavingsPercentage, 1e-9)
		recs := strings.Join(cmp.Recommendations, "\n")
		assert.NotContains(t, recs, "saves >75%", recs)
		assert.Contains(t, recs, "saves >50%", recs)
	})
	pm := fallbackPricingManager(t)
	for _, tc := range []struct {
		share       float64
		over, below string
	}{
		{75.000000000000014, "saves >75%", "saves >50%"},
		{50.000000000000014, "saves >50%", "saves >25%"},
		{25.000000000000007, "saves >25%", ""},
	} {
		t.Run(tc.over+" at its last bits", func(t *testing.T) {
			recs := strings.Join(pm.generateRecommendations(FileStatistics{}, config.StorageClassStandard,
				SavingsBreakdown{SavingsPercentage: tc.share}), "\n")
			assert.NotContains(t, recs, tc.over, recs)
			if tc.below != "" {
				assert.Contains(t, recs, tc.below, recs)
			}
		})
	}
}
