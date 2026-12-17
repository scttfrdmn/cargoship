package costs

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestSaving pins #2537's rule for a saving's figure: a saving under half a
// cent reads "under $0.01", not "$0.00", and a least under a cent "at least
// a fraction of a cent". A saving of nothing, a residue of a summing order's
// last bits, or one under nothing, reads as Dollars gives it.
func TestSaving(t *testing.T) {
	for _, tc := range []struct {
		name  string
		x     float64
		bound bool
		want  string
	}{
		{"a saving to the cent", 1.234, false, "$1.23"},
		{"a saving of half a cent", 0.005, false, "$0.01"},
		{"a saving under half a cent", 0.0049, false, "under $0.01"},
		{"a saving of a ten-thousandth of a cent", 1e-6, false, "under $0.01"},
		{"nothing", 0, false, "$0.00"},
		{"a last-bits residue", 6e-22, false, "$0.00"},
		{"under nothing by under a cent", -0.004, false, "$0.00"},
		{"under nothing", -0.2, false, "-$0.20"},
		{"a bound, rounded down", 9.186, true, "at least $9.18"},
		{"a bound of a cent", 0.0101, true, "at least $0.01"},
		{"a bound under a cent", 0.0095, true, "at least a fraction of a cent"},
		{"a bound of nothing", 0, true, "at least $0.00"},
		{"a bound under nothing", -0.2, true, "at least -$0.20"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, Saving(tc.x, tc.bound))
		})
	}
	assert.False(t, Saves(6e-22), "a last-bits residue isn't a saving")
	assert.True(t, Saves(1e-6), "a ten-thousandth of a cent is")
}

// TestEstimateWithComparison_SavesNoListsOfNoRequests pins the LIST line
// #2537's review found: 10,000 files in 10 chunks list 20 times either way,
// and on arm64 the saving was 6e-22 dollars, not 0, so estimate printed
// "LIST Request Cost Savings: $0.00/month (0 requests reduced)". It was one
// side's cost less the other's, and Go fused the multiplication into the
// subtraction. Each saving is now the cost of the requests saved.
func TestEstimateWithComparison_SavesNoListsOfNoRequests(t *testing.T) {
	ctx := context.Background()
	c := NewOfflineCalculator("us-east-1")
	cmp, err := c.EstimateWithComparisonOfSizes(ctx, 10_000, 10, float64(10_000*172)/(1<<30), config.StorageClassStandard, ComparisonSizes{})
	require.NoError(t, err)
	s := cmp.SavingsBreakdown
	require.Zero(t, s.ListRequestsSaved)
	assert.Zero(t, s.ListRequestCostSaved, "20 LISTs either way save nothing")
	require.Equal(t, 999, s.GetRequestsSaved)
	assert.Equal(t, c.calculateGetRequestCost(ctx, 999, config.StorageClassStandard), s.GetRequestCostSaved)
}
