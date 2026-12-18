package cost

import (
	"context"
	"fmt"
	"testing"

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
