package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/costs"
)

// comparison2503 is a chunked comparison whose naive and chunked layouts cost
// these a month and once, with the savings as the calculator works them out
// (EstimateWithComparisonOfSizes).
func comparison2503(naiveMonthly, naiveUpload, chunkedMonthly, chunkedUpload float64, bounded bool) *comparisonResult {
	naive, chunked := naiveMonthly+naiveUpload, chunkedMonthly+chunkedUpload
	savings := costs.SavingsBreakdown{TotalMonthlySavings: naive - chunked, AnnualSavings: 12 * (naive - chunked)}
	if naive > 0 {
		savings.SavingsPercentage = (naive - chunked) / naive * 100
	}
	return &comparisonResult{ComparisonEstimate: &costs.ComparisonEstimate{
		NaiveUploadCost:   &costs.CostEstimate{TotalMonthlyCost: naiveMonthly, TotalUploadCost: naiveUpload},
		ChunkedUploadCost: &costs.CostEstimate{TotalMonthlyCost: chunkedMonthly, TotalUploadCost: chunkedUpload},
		SavingsBreakdown:  savings,
		FileStats:         costs.FileStatistics{TotalFiles: 2000, EstimatedChunks: 4},
		PerObjectBounded:  bounded,
	}}
}

// TestEstimateTable_SaysAnIncreaseIsOne pins #2503 for estimate: its Total
// Monthly Savings printed SavingsPercentage as "(N% reduction)", so a chunked
// layout that costs more than the naive one was a negative reduction. As
// analyze's is (#2488), a higher cost is an increase, a lower one a
// reduction of a cost above zero, and a cost of nothing has no percentage.
func TestEstimateTable_SaysAnIncreaseIsOne(t *testing.T) {
	for _, tc := range []struct {
		name           string
		comparison     *comparisonResult
		want, notWant  string
		annual, notAnn string
	}{
		{"the chunks cost more", comparison2503(1, 0.10, 1.20, 0.02, false),
			"Total Monthly Savings:  $-0.12 (+$0.12, an increase)\n", "reduction", "Annual Savings:         $-1.44\n", "at least"},
		{"the chunks cost less", comparison2503(1, 0, 0.50, 0, false),
			"Total Monthly Savings:  $0.50 (50.0% reduction)\n", "increase", "Annual Savings:         $6.00\n", "at least"},
		{"nothing either way", comparison2503(0, 0, 0, 0, false),
			"Total Monthly Savings:  $0.00\n", "(", "Annual Savings:         $0.00\n", "at least"},
		// #2469: each side's per-object charges a bound, the savings the
		// least they can be.
		{"a bound, the chunks cost more", comparison2503(1, 0.10, 1.20, 0.02, true),
			"Total Monthly Savings:  at least $-0.12 (at most $0.12 more)\n", "an increase", "Annual Savings:         at least $-1.44\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			out := drainStdout(t, func() {
				err = outputTable(&costs.CostEstimate{StorageClass: cargoconfig.StorageClassStandard, TotalSizeGB: 1},
					nil, nil, tc.comparison, "/data")
			})
			require.NoError(t, err)
			assert.Contains(t, out, tc.want)
			assert.Contains(t, out, tc.annual)
			for _, line := range strings.Split(out, "\n") {
				if strings.Contains(line, "Total Monthly Savings") {
					assert.NotContains(t, line, tc.notWant)
				}
				if tc.notAnn != "" && strings.Contains(line, "Annual Savings") {
					assert.NotContains(t, line, tc.notAnn)
				}
			}
		})
	}
}
