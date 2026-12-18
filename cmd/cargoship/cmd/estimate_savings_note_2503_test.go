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
// (EstimateWithComparisonOfSizes): since #2522, a month's savings are of the
// monthly costs, and the annual savings 12 months and the upload once.
func comparison2503(naiveMonthly, naiveUpload, chunkedMonthly, chunkedUpload float64, bounded bool) *comparisonResult {
	monthly, upload := naiveMonthly-chunkedMonthly, naiveUpload-chunkedUpload
	savings := costs.SavingsBreakdown{TotalMonthlySavings: monthly, RequestCostSaved: upload, AnnualSavings: 12*monthly + upload}
	if naive := 12*naiveMonthly + naiveUpload; naive > 0 {
		savings.SavingsPercentage = savings.AnnualSavings / naive * 100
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
		// #2522: the chunks' month costs $0.20 more, and their upload $0.08
		// less, once. A month's savings were the $0.12 of the two, and the
		// annual savings 12 of them, -$1.44.
		{"the chunks cost more", comparison2503(1, 0.10, 1.20, 0.02, false),
			"Total Monthly Savings:  -$0.20 (+$0.20, an increase)\n", "reduction",
			"Annual Savings:         -$2.32 the first year (+$2.32, an increase), then -$2.40 a year\n", "reduction"},
		// #2502's review: "-$X.XX", not "$-X.XX" or "$-0.00".
		{"the chunks cost more by under a cent", comparison2503(1, 0, 1.004, 0, false),
			"Total Monthly Savings:  $0.00 (an increase of under $0.01)\n", "$-",
			"Annual Savings:         -$0.05 the first year (+$0.05, an increase), then -$0.05 a year\n", "$-"},
		{"the chunks cost less", comparison2503(1, 0, 0.50, 0, false),
			"Total Monthly Savings:  $0.50 (50.0% reduction)\n", "increase",
			"Annual Savings:         $6.00 the first year (50.0% reduction), then $6.00 a year\n", "increase"},
		// #2517's review: each reduction is of the naive cost its saving is
		// of. #2522: a month's, of the month's cost, with no upload in
		// either; of the month's and the upload's it would be 25.0%. The
		// first year's, of 12 months and the upload, which it saves once.
		{"the chunks cost less, with an upload cost", comparison2503(1, 1, 0.50, 0.50, false),
			"Total Monthly Savings:  $0.50 (50.0% reduction)\n", "increase",
			"Annual Savings:         $6.50 the first year (50.0% reduction), then $6.00 a year\n", "increase"},
		{"nothing either way", comparison2503(0, 0, 0, 0, false),
			"Total Monthly Savings:  $0.00\n", "(",
			"Annual Savings:         $0.00 the first year, then $0.00 a year\n", "("},
		// #2469: each side's per-object charges a bound, the savings the
		// least they can be.
		{"a bound, the chunks cost more", comparison2503(1, 0.10, 1.20, 0.02, true),
			"Total Monthly Savings:  at least -$0.20 (at most $0.20 more)\n", "an increase",
			"Annual Savings:         at least -$2.32 the first year (at most $2.32 more), then at least -$2.40 a year\n", "an increase"},
		// #2502's review: a lower bound rounds down. To the nearest it was
		// $9.19 and 91.9%.
		{"a bound, rounded", comparison2503(10, 0, 0.814, 0, true),
			"Total Monthly Savings:  at least $9.18 (at least 91.8% reduction)\n", "increase",
			"Annual Savings:         at least $110.23 the first year (at least 91.8% reduction), then at least $110.23 a year\n", "increase"},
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
				if strings.Contains(line, "Annual Savings") {
					assert.NotContains(t, line, tc.notAnn)
				}
			}
		})
	}
}
