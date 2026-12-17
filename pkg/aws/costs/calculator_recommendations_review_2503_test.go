package costs

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestEstimateRecommendations_SayNoneOrAllOnlyOfNoneOrAll pins #2517's
// review, N2 and N3. The PUT line rounded its share down on its own, so
// 20,010 files in 20,001 chunks, 9 fewer PUTs, read "0.0% fewer PUT
// requests", where CostChange never says 0.0 (#2519). It reads as CostChange
// does. And the INTELLIGENT_TIERING line printed a saving under half a cent
// as "saves $0.00/month of monitoring fees (89.9% reduction)".
func TestEstimateRecommendations_SayNoneOrAllOnlyOfNoneOrAll(t *testing.T) {
	ctx := context.Background()
	c := NewOfflineCalculator("us-east-1")
	gb := func(bytes int64) float64 { return float64(bytes) / (1 << 30) }

	t.Run("a few fewer PUTs", func(t *testing.T) {
		const files, chunks, size = 20_010, 20_001, 1 << 20
		cmp, err := c.EstimateWithComparisonOfSizes(ctx, files, chunks, gb(files*size), config.StorageClassStandard, ComparisonSizes{})
		require.NoError(t, err)
		require.Equal(t, 9, cmp.SavingsBreakdown.PutRequestsSaved)
		got := strings.Join(cmp.Recommendations, "\n")
		assert.Contains(t, got, "High file count - chunking needs fewer PUT requests (0.04% reduction), saving on request costs")
		assert.NotContains(t, got, "0.0%")
	})

	t.Run("monitoring fees under half a cent", func(t *testing.T) {
		// 1,000 files of 1 MiB, monitored, and 99,001 of 1 KiB, which
		// aren't, in 101 chunks: $0.0025 of fees to $0.0003.
		const big, small, chunks = 1_000, 99_001, 101
		total := int64(big)<<20 + int64(small)<<10
		cmp, err := c.EstimateWithComparisonOfSizes(ctx, big+small, chunks, gb(total), config.StorageClassIntelligentTiering,
			ComparisonSizes{Files: pricingfallback.SmallObjects{Objects: small, Bytes: int64(small) << 10}})
		require.NoError(t, err)
		got := strings.Join(cmp.Recommendations, "\n")
		assert.Contains(t, got, "INTELLIGENT_TIERING with 100k+ files - chunking saves under $0.01/month of monitoring fees (89.9% reduction)")
		assert.NotContains(t, got, "$0.00/month")
	})

	t.Run("a bound on the fees under a cent", func(t *testing.T) {
		// The least the saving can be is $0.0092, which says nothing of
		// what it is: the line gives no amount.
		got := strings.Join(c.generateChunkingRecommendations(FileStatistics{TotalFiles: 200_000},
			config.StorageClassIntelligentTiering, SavingsBreakdown{}, 0, 0.01, 0.0008, true), "\n")
		assert.Contains(t, got, "INTELLIGENT_TIERING with 100k+ files - chunking saves monitoring fees (at least 92.0% reduction)")
		assert.NotContains(t, got, "$0.00")
	})
}
