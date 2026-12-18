package costs

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestEstimateWithComparison_SavesTheUploadOnce pins #2522. A month's
// savings were the naive layout's monthly and one-time costs less the
// chunked layout's, and the annual savings 12 of them, so the upload's
// requests, paid once, were saved 12 times. A month saves the recurring
// costs; the first year saves 12 months and the upload once, and the
// percentage is of the naive layout's first-year cost.
func TestEstimateWithComparison_SavesTheUploadOnce(t *testing.T) {
	ctx := context.Background()
	c := NewOfflineCalculator("us-east-1")
	gb := func(bytes int64) float64 { return float64(bytes) / (1 << 30) }
	near := func(want, got float64) bool { return math.Abs(want-got) <= 1e-9*math.Max(1, math.Abs(want)) }

	for _, w := range []struct {
		name                 string
		files, chunks        int
		size                 int64
		sizesKnown, increase bool
	}{
		// Small files: their PUTs cost more than a year of their storage.
		{"50,000 files of 4 KiB in 50 chunks", 50_000, 50, 4 << 10, true, false},
		{"50,000 files of 4 KiB in 50 chunks, a bound", 50_000, 50, 4 << 10, false, false},
		// Large files: each chunk is sent in parts, so the upload costs
		// more, once.
		{"10 files of 1 GiB in 10 chunks", 10, 10, 1 << 30, true, true},
	} {
		for _, class := range []config.StorageClass{
			config.StorageClassStandard, config.StorageClassStandardIA, config.StorageClassIntelligentTiering,
			config.StorageClassGlacier, config.StorageClassDeepArchive,
		} {
			t.Run(w.name+", "+string(class), func(t *testing.T) {
				total := gb(int64(w.files) * w.size)
				var cmp *ComparisonEstimate
				var err error
				if w.sizesKnown {
					cmp, err = c.EstimateWithComparisonOfSizes(ctx, w.files, w.chunks, total, class, ComparisonSizes{})
				} else {
					cmp, err = c.EstimateWithComparisonForChunks(ctx, w.files, w.chunks, total, class)
				}
				require.NoError(t, err)
				naive, chunked, s := cmp.NaiveUploadCost, cmp.ChunkedUploadCost, cmp.SavingsBreakdown

				upload := naive.TotalUploadCost - chunked.TotalUploadCost
				require.NotZero(t, upload, "the case has an upload saving")
				require.Equal(t, w.increase, upload < 0, "the upload costs more")
				assert.True(t, near(upload, s.RequestCostSaved), "RequestCostSaved %v, want %v", s.RequestCostSaved, upload)

				monthly := naive.TotalMonthlyCost - chunked.TotalMonthlyCost
				assert.True(t, near(monthly, s.TotalMonthlySavings),
					"TotalMonthlySavings %v, want %v: a month's saving has no upload in it", s.TotalMonthlySavings, monthly)

				annual := 12*monthly + upload
				assert.True(t, near(annual, s.AnnualSavings), "AnnualSavings %v, want 12 months and the upload once, %v", s.AnnualSavings, annual)
				assert.False(t, near(12*(monthly+upload), s.AnnualSavings), "AnnualSavings %v counts the upload 12 times", s.AnnualSavings)

				firstYear := 12*naive.TotalMonthlyCost + naive.TotalUploadCost
				assert.True(t, near(annual/firstYear*100, s.SavingsPercentage),
					"SavingsPercentage %v, want %v: of the naive layout's first year", s.SavingsPercentage, annual/firstYear*100)
			})
		}
	}
}

// TestEstimateRecommendations_SayTheFirstYear pins #2522 for the Key
// Benefits lines. The annual savings, the first year's, read "Annual
// savings", and the percentage lines, of the first year's cost, said only
// "cost savings". With each side's per-object charges a bound, the annual
// line printed the least the chunks save to the nearest cent, as if it were
// what they save.
func TestEstimateRecommendations_SayTheFirstYear(t *testing.T) {
	c := NewOfflineCalculator("us-east-1")
	for _, tc := range []struct {
		name    string
		savings SavingsBreakdown
		bounded bool
		want    string
	}{
		{"meaningful", SavingsBreakdown{AnnualSavings: 150.239}, false, "💰 First-year savings: $150.24 - meaningful cost reduction"},
		{"significant", SavingsBreakdown{AnnualSavings: 1500.5}, false, "💰 First-year savings: $1500.50 - significant cost reduction!"},
		{"a bound", SavingsBreakdown{AnnualSavings: 150.239}, true, "💰 First-year savings: at least $150.23 - meaningful cost reduction"},
		{"over 75%", SavingsBreakdown{SavingsPercentage: 80}, false, "🎉 Excellent! CargoShip chunking saves >75% of this workload's first-year cost"},
		{"over 50%", SavingsBreakdown{SavingsPercentage: 60}, false, "✅ Great! CargoShip chunking saves >50% of this workload's first-year cost"},
		{"over 25%", SavingsBreakdown{SavingsPercentage: 30}, false, "👍 Good! CargoShip chunking saves >25% of this workload's first-year cost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(c.generateChunkingRecommendations(FileStatistics{TotalFiles: 10},
				config.StorageClassStandard, tc.savings, 0, 0, 0, tc.bounded), "\n")
			assert.Contains(t, got, tc.want)
			assert.NotContains(t, got, "Annual savings")
		})
	}
}
