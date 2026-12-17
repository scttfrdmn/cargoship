package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/costs"
)

// estimateTable2537 is estimate's table for files in chunks, totalling
// bytes in class, from the offline calculator.
func estimateTable2537(t *testing.T, files, chunks int, bytes int64, class cargoconfig.StorageClass) string {
	t.Helper()
	cmp, err := costs.NewOfflineCalculator("us-east-1").EstimateWithComparisonOfSizes(context.Background(), files, chunks,
		float64(bytes)/(1<<30), class, costs.ComparisonSizes{})
	require.NoError(t, err)
	var outErr error
	out := drainStdout(t, func() {
		outErr = outputTable(&costs.CostEstimate{StorageClass: class, TotalSizeGB: 1}, nil, nil, &comparisonResult{ComparisonEstimate: cmp}, "/data")
	})
	require.NoError(t, outErr)
	return out
}

// withPuts2537 is c with saved PUT requests saved.
func withPuts2537(c *comparisonResult, saved int) *comparisonResult {
	c.SavingsBreakdown.PutRequestsSaved = saved
	return c
}

// TestEstimateTable_GivesASavingUnderACent pins #2537 for estimate. A
// saving under half a cent printed "$0.00", as if nothing were saved:
// the Savings Breakdown's lines, and Total Monthly Savings beside its own
// reduction, "$0.00 (1.2% reduction)". It reads "under $0.01", as an
// increase under a cent does. And on arm64 the LIST line printed for no
// requests saved, "$0.00/month (0 requests reduced)": the saving was one
// side's cost less the other's, and Go fused the multiplication into the
// subtraction, leaving 6e-22 dollars.
func TestEstimateTable_GivesASavingUnderACent(t *testing.T) {
	t.Run("the small-files tutorial's tree", func(t *testing.T) {
		out := estimateTable2537(t, 10_000, 10, 10_000*172, cargoconfig.StorageClassStandard)
		assert.Contains(t, out, "   GET Request Cost Savings:         under $0.01/month (999 requests reduced)\n")
		assert.NotContains(t, out, "LIST Request Cost Savings", "20 LISTs either way save nothing")
		assert.NotContains(t, out, "$0.00/month (")
	})
	t.Run("485 files in 2 chunks of INTELLIGENT_TIERING", func(t *testing.T) {
		out := estimateTable2537(t, 485, 2, 10<<30, cargoconfig.StorageClassIntelligentTiering)
		assert.Contains(t, out, "   Monitoring Cost Savings:          under $0.01/month\n")
		assert.Contains(t, out, "🎯 Total Monthly Savings:  under $0.01 (0.5% reduction)\n")
		assert.Contains(t, out, "   PUT Request Cost Savings:         under $0.01 (one-time, 321 requests reduced)\n")
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, "Savings") {
				assert.NotContains(t, line, "$0.00", line)
			}
		}
	})
	for _, tc := range []struct {
		name       string
		comparison *comparisonResult
		want       []string
	}{
		{"a month's saving under half a cent", comparison2503(1, 0, 0.996, 0, false), []string{
			"🎯 Total Monthly Savings:  under $0.01 (0.4% reduction)\n",
			"📅 Annual Savings:         $0.05 the first year (0.4% reduction), then $0.05 a year\n",
		}},
		{"a year's saving under half a cent", comparison2503(1, 0, 0.9997, 0, false), []string{
			"📅 Annual Savings:         under $0.01 the first year (0.03% reduction), then under $0.01 a year\n",
		}},
		// #2469: the least the chunks save; one under a cent says only
		// that it is a fraction of one.
		{"a bound under a cent", comparison2503(1, 0, 0.9995, 0, true), []string{
			"🎯 Total Monthly Savings:  at least a fraction of a cent (at least 0.05% reduction)\n",
			"📅 Annual Savings:         at least a fraction of a cent the first year (at least 0.05% reduction), then at least a fraction of a cent a year\n",
		}},
		{"an upload that costs under a cent more", withPuts2537(comparison2503(1, 0, 1, 0.003, false), -600), []string{
			"   PUT Request Cost Increase:        under $0.01 (one-time, 600 more requests)\n",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			out := drainStdout(t, func() {
				err = outputTable(&costs.CostEstimate{StorageClass: cargoconfig.StorageClassStandard, TotalSizeGB: 1}, nil, nil, tc.comparison, "/data")
			})
			require.NoError(t, err)
			for _, want := range tc.want {
				assert.Contains(t, out, want)
			}
			for _, line := range strings.Split(out, "\n") {
				if strings.Contains(line, "Savings") || strings.Contains(line, "Increase") {
					assert.NotContains(t, line, "$0.00 (", line)
				}
			}
		})
	}
}
