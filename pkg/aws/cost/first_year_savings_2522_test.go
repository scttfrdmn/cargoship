package cost

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEstimateWithComparison_SavesTheUploadOnce pins #2522 for this
// package's comparison, which no command calls. Its TotalCost is a month's
// cost with the upload's requests in it, and the annual savings were 12 of
// its savings, the upload saved 12 times. As the costs package's, a month
// saves the recurring costs, and the first year 12 months and the upload
// once.
func TestEstimateWithComparison_SavesTheUploadOnce(t *testing.T) {
	pm := fallbackPricingManager(t)
	near := func(want, got float64) bool { return math.Abs(want-got) <= 1e-9*math.Max(1, math.Abs(want)) }
	const files, chunks = 50_000, 50
	totalGB := float64(files) * 4 / (1024 * 1024)
	for class := range minBillableKB {
		t.Run(string(class), func(t *testing.T) {
			cmp, err := pm.EstimateWithComparison(context.Background(), files, totalGB, class, "us-east-1", chunks)
			require.NoError(t, err)
			naive, chunked, s := cmp.NaiveUploadCost, cmp.ChunkedUploadCost, cmp.SavingsBreakdown

			upload := naive.RequestCost - chunked.RequestCost
			require.Positive(t, upload, "the chunks need fewer requests")
			monthly := (naive.TotalCost - naive.RequestCost) - (chunked.TotalCost - chunked.RequestCost)
			assert.True(t, near(monthly, s.TotalMonthlySavings), "TotalMonthlySavings %v, want %v", s.TotalMonthlySavings, monthly)
			assert.True(t, near(12*monthly+upload, s.AnnualSavings), "AnnualSavings %v, want %v", s.AnnualSavings, 12*monthly+upload)
			firstYear := 12*(naive.TotalCost-naive.RequestCost) + naive.RequestCost
			assert.True(t, near((12*monthly+upload)/firstYear*100, s.SavingsPercentage), "SavingsPercentage %v", s.SavingsPercentage)
			for _, rec := range cmp.Recommendations {
				assert.NotContains(t, rec, "Annual savings")
				assert.False(t, strings.HasSuffix(rec, "cost savings for this workload"), rec)
			}
		})
	}
}
