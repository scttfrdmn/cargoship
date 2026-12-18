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
			"Total Monthly Savings:  -$0.12 (+$0.12, an increase)\n", "reduction", "Annual Savings:         -$1.44\n", "at least"},
		// #2502's review: "-$X.XX", not "$-X.XX" or "$-0.00".
		{"the chunks cost more by under a cent", comparison2503(1, 0, 1.004, 0, false),
			"Total Monthly Savings:  $0.00 (an increase of under $0.01)\n", "$-", "Annual Savings:         -$0.05\n", "at least"},
		{"the chunks cost less", comparison2503(1, 0, 0.50, 0, false),
			"Total Monthly Savings:  $0.50 (50.0% reduction)\n", "increase", "Annual Savings:         $6.00\n", "at least"},
		// #2517's review: the reduction is of the naive monthly and upload
		// costs, which the savings are of; of the monthly cost alone it
		// was 100.0%.
		{"the chunks cost less, with an upload cost", comparison2503(1, 1, 0.50, 0.50, false),
			"Total Monthly Savings:  $1.00 (50.0% reduction)\n", "increase", "Annual Savings:         $12.00\n", "at least"},
		{"nothing either way", comparison2503(0, 0, 0, 0, false),
			"Total Monthly Savings:  $0.00\n", "(", "Annual Savings:         $0.00\n", "at least"},
		// #2469: each side's per-object charges a bound, the savings the
		// least they can be.
		{"a bound, the chunks cost more", comparison2503(1, 0.10, 1.20, 0.02, true),
			"Total Monthly Savings:  at least -$0.12 (at most $0.12 more)\n", "an increase", "Annual Savings:         at least -$1.44\n", ""},
		// #2502's review: a lower bound rounds down. To the nearest it was
		// $9.19 and 91.9%.
		{"a bound, rounded", comparison2503(10, 0, 0.814, 0, true),
			"Total Monthly Savings:  at least $9.18 (at least 91.8% reduction)\n", "increase", "Annual Savings:         at least $110.23\n", ""},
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
				// #2517's review: no annual note until #2522. AnnualSavings
				// is the monthly savings times 12, which counts the one-time
				// upload's saving 12 times, so an increase from it is wrong:
				// "+$1.44" is $2.32 in the first year.
				if strings.Contains(line, "Annual Savings") {
					assert.NotContains(t, line, "(", "an annual note")
				}
			}
		})
	}
}
