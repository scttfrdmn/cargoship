package cost

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// fmaSizesGB are sizes for #2556's rows, of whole bytes as a size is
// given: each a product with a storage price whose rounding a fused
// multiply-subtract leaves behind.
var fmaSizesGB = func() []float64 {
	var sizes []float64
	for _, bytes := range []int64{322122547, 1825361101, 3543348019, 10 << 30, 132559870623, 1000 << 30, 2834274085546} {
		sizes = append(sizes, float64(bytes)/(1<<30))
	}
	return sizes
}()

// TestEstimateArchival_BillsNoMinimumWhereNoneIsBilled pins #2556's second
// gate: minimum_size_penalty is the storage billed beyond the data's size.
// It was the billed cost less the data's size times the price, and arm64
// fuses that multiplication into the subtraction, so where S3 bills the
// data's size and nothing more it was the product's rounding, up to 2e-16,
// where amd64 gives 0. The penalty is still there where S3 bills one.
func TestEstimateArchival_BillsNoMinimumWhereNoneIsBilled(t *testing.T) {
	ctx := context.Background()
	for name, pricing := range map[string]*config.PricingConfig{
		"list prices": {Currency: "USD", PricingCacheDuration: "1h"},
		"a contract": {Currency: "USD", PricingCacheDuration: "1h",
			Discounts: []config.Discount{{Name: "EDP", Percent: 10}}},
	} {
		pm, err := NewPricingManager(pricing, aws.Config{}, nil)
		require.NoError(t, err)
		for _, class := range []config.StorageClass{config.StorageClassStandard,
			config.StorageClassIntelligentTiering, config.StorageClassStandardIA, config.StorageClassGlacierIR} {
			for _, sizeGB := range fmaSizesGB {
				t.Run(fmt.Sprintf("%s/%s/%.4g GB", name, class, sizeGB), func(t *testing.T) {
					// 10 objects: each is over the 128 KB minimum.
					e, err := pm.EstimateArchivalCost(ctx, sizeGB, 10, class, "us-east-1")
					require.NoError(t, err)
					assert.Zero(t, e.Breakdown.StorageBreakdown["minimum_size_penalty"])
				})
			}
		}
		t.Run(name+"/a penalty", func(t *testing.T) {
			// 1,048,576 objects of 1 KiB, each billed at 128 KiB.
			e, err := pm.EstimateArchivalCost(ctx, 1, 1<<20, config.StorageClassStandardIA, "us-east-1")
			require.NoError(t, err)
			assert.InDelta(t, 127*e.Breakdown.StorageBreakdown[string(config.StorageClassStandardIA)],
				e.Breakdown.StorageBreakdown["minimum_size_penalty"], 1e-9)
		})
	}
}

// TestEstimateWithComparison_BillsNoMinimumWhereNoneIsBilled is the gate
// above in the comparison's list-price estimates, which work the penalty
// apart.
func TestEstimateWithComparison_BillsNoMinimumWhereNoneIsBilled(t *testing.T) {
	pm := fallbackPricingManager(t)
	for _, sizeGB := range fmaSizesGB {
		t.Run(fmt.Sprintf("%.4g GB", sizeGB), func(t *testing.T) {
			cmp, err := pm.EstimateWithComparison(context.Background(), 10, sizeGB, config.StorageClassStandard, "us-east-1", 1)
			require.NoError(t, err)
			assert.Zero(t, cmp.NaiveUploadCost.Breakdown.StorageBreakdown["minimum_size_penalty"])
			assert.Zero(t, cmp.ChunkedUploadCost.Breakdown.StorageBreakdown["minimum_size_penalty"])
			assert.Zero(t, cmp.SavingsBreakdown.MinimumSizePenaltySaved)
		})
	}
}

// TestEstimateArchival_TransferHasNoContractSavings pins #2556's third
// gate: the upload's transfer is at list prices, which no contract
// discounts, so its _list_net saves nothing. Its list and net were the size
// times the price, and the savings the one less the other, which arm64
// fused into a multiply-subtract: the product's rounding. Upload transfer
// is free today; a price of it is injected.
func TestEstimateArchival_TransferHasNoContractSavings(t *testing.T) {
	pm := fallbackPricingManager(t)
	pm.setCachedPrice(transferCacheKey("upload", "us-east-1"), 0.09, "fallback")
	for _, sizeGB := range fmaSizesGB {
		t.Run(fmt.Sprintf("%.4g GB", sizeGB), func(t *testing.T) {
			e, err := pm.EstimateArchivalCost(context.Background(), sizeGB, 10, config.StorageClassStandard, "us-east-1")
			require.NoError(t, err)
			require.Positive(t, e.DataTransferCost)
			assert.Equal(t, e.DataTransferCost, e.DataTransferCostListNet.ListCost)
			assert.Equal(t, e.DataTransferCost, e.DataTransferCostListNet.NetCost)
			assert.Zero(t, e.DataTransferCostListNet.Savings)
		})
	}
}

// TestProjectBudgetStatus_ProjectsOverOnlyOverTheCap pins #2556's review
// (L3): `budget status` says a project will exceed its budget, or its
// volume quota, where the history's daily rate carried projectionDays on
// is over it. Go may fuse that multiplication into the sum, so a
// projection of exactly the cap, $0.10 over 5 days carried 30 days on
// against a cap of $0.70, read 0.70000000000000007 on arm64, and others
// read over it on amd64. Over is over by more than the figure's last bits.
func TestProjectBudgetStatus_ProjectsOverOnlyOverTheCap(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name             string
		spend, cap, want float64
		days             int
		over             bool
	}{
		{"$0.10 over 5 days, a cap of $0.70: over on arm64", 0.10, 0.70, 0.70, 5, false},
		{"$0.05 over 5 days, a cap of $0.35: over on arm64", 0.05, 0.35, 0.35, 5, false},
		{"$0.04 over 24 days, a cap of $0.09: over on arm64", 0.04, 0.09, 0.09, 24, false},
		{"$0.11 over 3 days, a cap of $1.21: over on amd64", 0.11, 1.21, 1.21, 3, false},
		{"$0.19 over 15 days, a cap of $0.57: over on amd64", 0.19, 0.57, 0.57, 15, false},
		{"$0.10 over 5 days, a cap of $0.69", 0.10, 0.69, 0.70, 5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateBudgetStore(t)
			m, err := NewManager(testCostConfig(), aws.Config{}, nil)
			require.NoError(t, err)
			// The same figures as a volume quota, in GB.
			require.NoError(t, m.SetProjectBudget("p", tc.cap, tc.cap, 0.8, 0.8))
			m.GetReporter().RecordCost(CostRecord{ProjectID: "p", Cost: tc.spend, SizeGB: tc.spend,
				Timestamp: now.AddDate(0, 0, 1-tc.days), Currency: "USD"})

			st, err := m.projectBudgetStatusAt("p", now)
			require.NoError(t, err)
			require.Equal(t, tc.days, st.DaysElapsed)
			require.InDelta(t, tc.want, st.ProjectedEOPSpend, 1e-12)
			require.InDelta(t, tc.want, st.ProjectedEOPVolume, 1e-12)
			assert.Equal(t, tc.over, st.WillExceedBudget, "the budget")
			assert.Equal(t, tc.over, st.WillExceedVolume, "the volume quota")
		})
	}
}

// TestPeriodVolume_ProjectsOverOnlyOverTheQuota is the rule above in a
// budget period's volume (#2556's review, round 2): its projection is the
// period's (BudgetPeriod.ProjectEndOfPeriodSpend), of GB, and its
// will_exceed_volume took a projection of exactly the quota as over it,
// where its will_exceed_budget no longer did. June 2024 has 30 days: on
// June 6, 5 have passed and 24 remain.
func TestPeriodVolume_ProjectsOverOnlyOverTheQuota(t *testing.T) {
	for _, tc := range []struct {
		name          string
		volume, quota float64
		day           int
		over          bool
	}{
		{"0.05 GB on June 6, a quota of 0.29 GB: over on arm64", 0.05, 0.29, 6, false},
		{"0.10 GB on June 6, a quota of 0.58 GB: over on arm64", 0.10, 0.58, 6, false},
		{"0.20 GB on June 5, a quota of 1.45 GB: over on arm64", 0.20, 1.45, 5, false},
		{"0.01 GB on June 2, a quota of 0.29 GB: over on amd64", 0.01, 0.29, 2, false},
		{"0.02 GB on June 3, a quota of 0.29 GB: over on amd64", 0.02, 0.29, 3, false},
		{"0.10 GB on June 6, a quota of 0.57 GB", 0.10, 0.57, 6, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateBudgetStore(t)
			m, err := NewManager(testCostConfig(), aws.Config{}, nil)
			require.NoError(t, err)
			now := time.Date(2024, 6, tc.day, 12, 0, 0, 0, time.UTC)
			m.GetReporter().RecordCost(CostRecord{ProjectID: "p", SizeGB: tc.volume,
				Timestamp: time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC), Currency: "USD"})
			p := config.BudgetPeriod{Type: config.BudgetPeriodMonthly, MaxVolumeGB: tc.quota}
			start, end, err := p.GetPeriodBounds(now)
			require.NoError(t, err)

			status := map[string]interface{}{}
			m.addPeriodVolume(status, p, start, end, now)
			require.InDelta(t, tc.volume*29/float64(tc.day-1), status["projected_eop_volume"], 1e-12)
			assert.Equal(t, tc.over, status["will_exceed_volume"])
		})
	}
}
