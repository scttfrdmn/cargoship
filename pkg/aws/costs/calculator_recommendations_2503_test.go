package costs

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestEstimateRecommendations_SayWhatChunkingSaves pins #2503's review
// items, calculator.go's hard-coded figures. estimate's recommendations said
// "chunking reduces monitoring fees by 99.9%" of any INTELLIGENT_TIERING
// tree of over 100,000 files, and "chunking reduces PUT requests by 99%" of
// any tree of over 10,000. Neither was worked out. Files under 128 KB pay no
// monitoring fee, so the chunks, which do, raise the fees; and files packed
// one to a chunk need no fewer PUTs. Each line gives the comparison's own
// figure now, or isn't given.
func TestEstimateRecommendations_SayWhatChunkingSaves(t *testing.T) {
	ctx := context.Background()
	c := NewOfflineCalculator("us-east-1")
	it := config.StorageClassIntelligentTiering
	gb := func(bytes int64) float64 { return float64(bytes) / (1 << 30) }
	recs := func(t *testing.T, cmp *ComparisonEstimate) string {
		t.Helper()
		return strings.Join(cmp.Recommendations, "\n")
	}

	t.Run("small files, unmonitored where the chunks are", func(t *testing.T) {
		const files, size = 200_000, 4 << 10
		cmp, err := c.EstimateWithComparisonOfSizes(ctx, files, 10, gb(files*size), it,
			ComparisonSizes{Files: pricingfallback.SmallObjects{Objects: files, Bytes: files * size}})
		require.NoError(t, err)
		require.Negative(t, cmp.SavingsBreakdown.MonitoringCostSaved, "the chunks pay the fee the files don't")
		got := recs(t, cmp)
		assert.NotContains(t, got, "by 99.9%")
		assert.NotContains(t, got, "monitoring fees", "chunking raises them")
		assert.NotContains(t, got, "Small files", "INTELLIGENT_TIERING bills no minimum size")
	})

	t.Run("large files, monitored either way", func(t *testing.T) {
		const files, chunks, size = 400_000, 4_000, 1 << 20
		cmp, err := c.EstimateWithComparisonOfSizes(ctx, files, chunks, gb(files*size), it, ComparisonSizes{})
		require.NoError(t, err)
		got := recs(t, cmp)
		// 396,000 fewer objects at $0.0025 per 1,000.
		assert.Contains(t, got, "INTELLIGENT_TIERING with 100k+ files - chunking saves $0.99/month of monitoring fees (99.0% reduction)")
		assert.NotContains(t, got, "99.9%")
		saved, naive := cmp.SavingsBreakdown.PutRequestsSaved, cmp.NaiveUploadCost.UploadRequests
		require.Positive(t, saved)
		note, _ := CostChange(float64(naive), float64(naive)-float64(saved), false)
		assert.Contains(t, got, "High file count - chunking needs fewer PUT requests "+note+", saving on request costs")
		assert.NotContains(t, got, "by 99%")
	})

	t.Run("all but a few", func(t *testing.T) {
		// 20,000 PUTs to 10: 99.95% fewer, which is short of all of them.
		const files, size = 20_000, 4 << 10
		cmp, err := c.EstimateWithComparisonOfSizes(ctx, files, 10, gb(files*size), config.StorageClassStandard, ComparisonSizes{})
		require.NoError(t, err)
		got := recs(t, cmp)
		assert.Contains(t, got, "chunking needs fewer PUT requests (99.9% reduction)")
		assert.NotContains(t, got, "100.0%")
	})

	t.Run("a bound", func(t *testing.T) {
		// The sizes aren't known: the files are billed the least S3 can
		// bill them, the chunks the most (#2469), so the saving is the
		// least it can be.
		const files, chunks, size = 400_000, 4_000, 1 << 20
		cmp, err := c.EstimateWithComparisonForChunks(ctx, files, chunks, gb(files*size), it)
		require.NoError(t, err)
		require.True(t, cmp.PerObjectBounded)
		// At their least the files' bytes may sit in a few objects, the
		// rest unmonitored, so chunking may raise the fees.
		require.LessOrEqual(t, cmp.SavingsBreakdown.MonitoringCostSaved, 0.0)
		got := recs(t, cmp)
		assert.NotContains(t, got, "monitoring fees")
		assert.NotContains(t, got, "99.9%")
	})

	t.Run("a bound that saves", func(t *testing.T) {
		// The least the fees' saving can be, rounded down (#2502's review).
		got := strings.Join(c.generateChunkingRecommendations(FileStatistics{TotalFiles: 200_000}, it, SavingsBreakdown{},
			0, 1, 0.0746, true), "\n")
		assert.Contains(t, got, "chunking saves at least $0.92/month of monitoring fees (at least 92.5% reduction)")
	})

	t.Run("a file to a chunk", func(t *testing.T) {
		const files, size = 20_000, 1 << 20
		cmp, err := c.EstimateWithComparisonOfSizes(ctx, files, files, gb(files*size), config.StorageClassStandard, ComparisonSizes{})
		require.NoError(t, err)
		require.LessOrEqual(t, cmp.SavingsBreakdown.PutRequestsSaved, 0, "as many chunks as files need as many PUTs")
		got := recs(t, cmp)
		assert.NotContains(t, got, "PUT requests", "chunking saves none")
	})
}

// TestEstimateRecommendations_SayAClassesMinimumOnlyWhereItHasOne pins a
// line #2503's review found: "Small files (<40 KB average) - chunking
// eliminates 4x minimum size penalty on archive tiers" was said of any tree
// of small files, in INTELLIGENT_TIERING and STANDARD too, which bill no
// minimum size; and its "4x" and "2-4x" were written in. The line names
// the class's own minimum, or GLACIER's and DEEP_ARCHIVE's 40 KB an object,
// and is given only where chunking saves storage.
func TestEstimateRecommendations_SayAClassesMinimumOnlyWhereItHasOne(t *testing.T) {
	c := NewOfflineCalculator("us-east-1")
	recs := func(class config.StorageClass, avgKB, saved float64) string {
		return strings.Join(c.generateChunkingRecommendations(FileStatistics{TotalFiles: 1000, AverageFileSizeKB: avgKB}, class,
			SavingsBreakdown{MinimumSizePenaltySaved: saved}, 0, 0, 0, false), "\n")
	}
	for _, class := range []config.StorageClass{config.StorageClassIntelligentTiering, config.StorageClassStandard} {
		assert.NotContains(t, recs(class, 4, 1), "Small files", "%s bills no minimum size", class)
	}
	for _, class := range []config.StorageClass{config.StorageClassStandardIA, config.StorageClassOneZoneIA, config.StorageClassGlacierIR} {
		assert.Contains(t, recs(class, 100, 1), fmt.Sprintf(
			"Small files (under 128 KB average) - %s bills each object at least 128 KB; chunking stores fewer objects", class))
	}
	for _, class := range []config.StorageClass{config.StorageClassGlacier, config.StorageClassDeepArchive} {
		got := recs(class, 4, 1)
		assert.Contains(t, got, fmt.Sprintf(
			"Small files (under 128 KB average) - %s adds 40 KB to each object it stores; chunking adds it to fewer", class))
		assert.NotContains(t, got, "4x", "a multiple written in")
	}
	assert.NotContains(t, recs(config.StorageClassStandardIA, 200, 1), "Small files", "over the minimum")
	assert.NotContains(t, recs(config.StorageClassStandardIA, 4, 0), "Small files", "chunking saves no storage")

	t.Run("an estimate", func(t *testing.T) {
		const files, size = 20_000, 4 << 10
		ctx := context.Background()
		for class, want := range map[config.StorageClass]bool{
			config.StorageClassStandardIA:         true,
			config.StorageClassIntelligentTiering: false,
			config.StorageClassStandard:           false,
		} {
			cmp, err := c.EstimateWithComparisonOfSizes(ctx, files, 10, float64(files*size)/(1<<30), class,
				ComparisonSizes{Files: pricingfallback.SmallObjects{Objects: files, Bytes: files * size}})
			require.NoError(t, err)
			got := strings.Join(cmp.Recommendations, "\n")
			if want {
				assert.Contains(t, got, "Small files (under 128 KB average) - STANDARD_IA bills each object at least 128 KB", "%s", class)
				continue
			}
			assert.NotContains(t, got, "Small files", "%s bills no minimum size", class)
		}
	})
}
