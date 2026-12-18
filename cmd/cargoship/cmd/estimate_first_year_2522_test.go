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

// TestEstimateTable_SavesTheUploadOnce pins #2522 for estimate's comparison.
// Each side's "Total Cost" was its month's cost and its upload's, as a cost
// a month; Total Monthly Savings had the upload's saving in it, and Annual
// Savings was 12 of those, the upload saved 12 times. 50,000 files of 4 KiB
// in STANDARD, which bills no minimum size, save nothing a month and $0.25
// of PUTs once; Total Monthly Savings read $0.25 (98.2% reduction), and
// Annual Savings $3.00.
func TestEstimateTable_SavesTheUploadOnce(t *testing.T) {
	const files, chunks, size = 50_000, 50, 4 << 10
	c := costs.NewOfflineCalculator("us-east-1")
	cmp, err := c.EstimateWithComparisonOfSizes(context.Background(), files, chunks, float64(files*size)/(1<<30),
		cargoconfig.StorageClassStandard, costs.ComparisonSizes{})
	require.NoError(t, err)

	var outErr error
	out := drainStdout(t, func() {
		outErr = outputTable(&costs.CostEstimate{StorageClass: cargoconfig.StorageClassStandard, TotalSizeGB: 1},
			nil, nil, &comparisonResult{ComparisonEstimate: cmp}, "/data")
	})
	require.NoError(t, outErr)

	for _, want := range []string{
		// Both store 0.19 GB, $0.05 a year; the files' 50,000 PUTs cost
		// $0.25 more than the chunks' 50.
		"   First-Year Cost:    $0.30 (12 months and the one-time requests)\n",
		"   First-Year Cost:    $0.05 (12 months and the one-time requests)\n",
		"   PUT Request Cost Savings:         $0.25 (one-time, 49,950 requests reduced)\n",
		"🎯 Total Monthly Savings:  $0.00\n",
		"📅 Annual Savings:         $0.25 the first year (82.5% reduction), then $0.00 a year\n",
	} {
		assert.Contains(t, out, want)
	}
	assert.NotContains(t, out, "Total Cost:")
}

// TestEstimateTable_ShowsAnUploadThatCostsMore pins #2522's breakdown line.
// The monthly savings no longer have the upload in them, so an upload that
// costs more, as a tree of large files sent in parts does, shows in the
// breakdown; only a saving did.
func TestEstimateTable_ShowsAnUploadThatCostsMore(t *testing.T) {
	cmp := comparison2503(1, 0.02, 1, 0.10, false)
	cmp.SavingsBreakdown.PutRequestsSaved = -16_000
	var err error
	out := drainStdout(t, func() {
		err = outputTable(&costs.CostEstimate{StorageClass: cargoconfig.StorageClassStandard, TotalSizeGB: 1},
			nil, nil, cmp, "/data")
	})
	require.NoError(t, err)
	assert.Contains(t, out, "   PUT Request Cost Increase:        $0.08 (one-time, 16,000 more requests)\n")
	assert.Contains(t, out, "📅 Annual Savings:         -$0.08 the first year (+$0.08, an increase), then $0.00 a year\n")
	for _, line := range strings.Split(out, "\n") {
		assert.NotContains(t, line, "-16,000")
	}
}
