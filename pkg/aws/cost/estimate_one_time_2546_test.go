package cost

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// TestEstimate_MonthlyIsApartFromTheUpload pins #2546: an estimate's total
// was its month of storage and monitoring and its upload's requests and
// transfer, and `cost estimate` gave it as a cost a month, so a million
// objects of 1 KiB read about $5 a month, where their storage is 2 cents.
// MonthlyCost is storage and monitoring, OneTimeCost the upload's, paid once,
// and TotalCost stays the first month's, the two together.
func TestEstimate_MonthlyIsApartFromTheUpload(t *testing.T) {
	pm := fallbackPricingManager(t)
	ctx := context.Background()
	const kib = 1.0 / (1 << 20) // a KiB, in GiB

	archival := func(gb float64, objects int64, class config.StorageClass) func(t *testing.T) *CostEstimate {
		return func(t *testing.T) *CostEstimate {
			e, err := pm.EstimateArchivalCost(ctx, gb, objects, class, "us-east-1")
			require.NoError(t, err)
			return e
		}
	}
	comparison := func(naive bool, class config.StorageClass) func(t *testing.T) *CostEstimate {
		return func(t *testing.T) *CostEstimate {
			c, err := pm.EstimateWithComparison(ctx, 1000, 1000*1024*kib, class, "us-east-1", 10)
			require.NoError(t, err)
			if naive {
				return c.NaiveUploadCost
			}
			return c.ChunkedUploadCost
		}
	}
	for _, tc := range []struct {
		name     string
		estimate func(t *testing.T) *CostEstimate
		// monitored says the class charges a monitoring fee on these objects.
		monitored bool
	}{
		{"a million objects of 1 KiB in STANDARD", archival(1_000_000*kib, 1_000_000, config.StorageClassStandard), false},
		{"a million objects of 1 MiB in INTELLIGENT_TIERING", archival(1_000_000*1024*kib, 1_000_000, config.StorageClassIntelligentTiering), true},
		{"a million objects of 1 KiB in DEEP_ARCHIVE", archival(1_000_000*kib, 1_000_000, config.StorageClassDeepArchive), false},
		{"the objects assumed, in GLACIER_IR", archival(10, 0, config.StorageClassGlacierIR), false},
		{"the comparison's files, in INTELLIGENT_TIERING", comparison(true, config.StorageClassIntelligentTiering), true},
		{"the comparison's chunks, in INTELLIGENT_TIERING", comparison(false, config.StorageClassIntelligentTiering), true},
		{"the comparison's files, in STANDARD_IA", comparison(true, config.StorageClassStandardIA), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.estimate(t)
			require.Positive(t, e.RequestCost)
			monitoring := e.Breakdown.ServiceBreakdown["monitoring"]
			assert.Equal(t, tc.monitored, monitoring > 0, "the monitoring fee")
			assert.InDelta(t, e.StorageCost+monitoring, e.MonthlyCost, 1e-12, "a month: storage and monitoring, no requests")
			assert.InDelta(t, e.RequestCost+e.DataTransferCost, e.OneTimeCost, 1e-12, "once: the upload's requests and transfer")
			assert.InDelta(t, e.MonthlyCost+e.OneTimeCost, e.TotalCost, 1e-12, "the first month: both")
		})
	}

	t.Run("the requests dominate, and are paid once", func(t *testing.T) {
		e := archival(1_000_000*kib, 1_000_000, config.StorageClassStandard)(t)
		assert.Greater(t, e.OneTimeCost, 100*e.MonthlyCost, "a million PUTs cost far more than a GiB's month")
		assert.Less(t, e.MonthlyCost, e.RequestCost)
	})

	t.Run("each at list and net", func(t *testing.T) {
		e := archival(1_000_000*1024*kib, 1_000_000, config.StorageClassIntelligentTiering)(t)
		near := func(want, got pricelist.Amount, what string) {
			t.Helper()
			assert.InDelta(t, want.ListCost, got.ListCost, 1e-12, what+" at list")
			assert.InDelta(t, want.NetCost, got.NetCost, 1e-12, what+" net")
			assert.InDelta(t, want.Savings, got.Savings, 1e-12, what+"'s savings")
		}
		require.Positive(t, e.MonitoringCostListNet.ListCost)
		near(e.StorageCostListNet.Plus(e.MonitoringCostListNet), e.MonthlyCostListNet, "a month")
		near(e.RequestCostListNet.Plus(e.DataTransferCostListNet), e.OneTimeCostListNet, "once")
		near(e.MonthlyCostListNet.Plus(e.OneTimeCostListNet), e.TotalCostListNet, "the first month")
		assert.Equal(t, e.MonthlyCost, e.MonthlyCostListNet.NetCost)
		assert.Equal(t, e.OneTimeCost, e.OneTimeCostListNet.NetCost)
	})
}
