package cost

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #1276: per-class billing rules the comparison estimates must apply. Each
// defect made an estimate, and so the budget gate, too low.

// minBillableKB is S3's minimum billable object size by class: smaller objects
// are billed as this size. STANDARD and INTELLIGENT_TIERING have none.
var minBillableKB = map[config.StorageClass]float64{
	config.StorageClassStandard:           0,
	config.StorageClassIntelligentTiering: 0,
	config.StorageClassStandardIA:         128,
	config.StorageClassOneZoneIA:          128,
	config.StorageClassGlacierIR:          128,
	config.StorageClassGlacier:            40,
	config.StorageClassDeepArchive:        40,
}

func fallbackPricingManager(t *testing.T) *PricingManager {
	t.Helper()
	pm, err := NewPricingManager(&config.PricingConfig{Currency: "USD", PricingCacheDuration: "1h"}, aws.Config{}, nil)
	require.NoError(t, err)
	return pm
}

func TestCalculateChargedSize_PerClass(t *testing.T) {
	pm := fallbackPricingManager(t)
	const files = 1000
	gb := func(kb float64) float64 { return files * kb / (1024 * 1024) }
	for class, minKB := range minBillableKB {
		t.Run(string(class), func(t *testing.T) {
			want := gb(10)
			if minKB > 0 {
				want = gb(minKB)
			}
			assert.InDelta(t, want, pm.calculateChargedSize(files, gb(10), class, 10), 1e-12,
				"10 KB objects are billed at the class minimum")
			assert.InDelta(t, gb(256), pm.calculateChargedSize(files, gb(256), class, 256), 1e-12,
				"objects above the minimum are billed as they are")
		})
	}
}

// TestEstimateWithComparison_TotalIsItsParts: for every class, each estimate's
// total is its storage, request, transfer and monitoring costs, and only
// INTELLIGENT_TIERING objects pay the monitoring fee. #2469: given totals
// alone, a comparison charges the fee on as few files as can be 128 KB or
// more, and on as many chunks: it never claims more savings than S3 would
// give. 10,000 files of 1 MiB were charged as 10,000 monitored objects; as
// few as one can be.
func TestEstimateWithComparison_TotalIsItsParts(t *testing.T) {
	pm := fallbackPricingManager(t)
	const files, chunks = 10000, 10
	for class := range minBillableKB {
		for _, avgKB := range []float64{1024, 64} {
			totalGB := files * avgKB / (1024 * 1024)
			cmp, err := pm.EstimateWithComparison(context.Background(), files, totalGB, class, "us-east-1", chunks)
			require.NoError(t, err)
			// The fewest files of 128 KB or more: none for 64 KB, one for
			// 1 MiB (it can hold all but 128 KB less a byte of each other).
			// The most chunks: all 10, each well over 128 KB.
			leastFiles := map[float64]int{1024: 1, 64: 0}[avgKB]
			for _, e := range []struct {
				name      string
				est       *CostEstimate
				monitored int
				objKB     float64
			}{
				{"naive", cmp.NaiveUploadCost, leastFiles, avgKB},
				{"chunked", cmp.ChunkedUploadCost, chunks, totalGB * 1024 * 1024 / chunks},
			} {
				monitoring := e.est.Breakdown.ServiceBreakdown["monitoring"]
				want := 0.0
				if class == config.StorageClassIntelligentTiering {
					want = float64(e.monitored) / 1000 * 0.0025
				}
				assert.InDelta(t, want, monitoring, 1e-12, "%s %s, %.0f KB objects: monitoring fee", class, e.name, e.objKB)
				assert.InDelta(t, e.est.StorageCost+e.est.RequestCost+e.est.DataTransferCost+monitoring, e.est.TotalCost, 1e-12,
					"%s %s, %.0f KB objects: the total is its parts", class, e.name, e.objKB)
			}
		}
	}
}

// TestEstimateWithComparison_BillsTheChunksMinimumAtItsMost pins #2469's
// second item for the 128 KB minimum. Given totals alone, the chunks were
// billed it by their average size, and 2 chunks of 62.5 MiB in all average
// far over 128 KB, so they were billed at their size. Either can be all but
// empty, and billed at 128 KB, so CargoShip's side is billed the most S3 can
// bill it: its size and 128 KB more. The files' side stays at the least,
// the minimum on their average: 1,000 files of 64 KB at 128 KB each.
func TestEstimateWithComparison_BillsTheChunksMinimumAtItsMost(t *testing.T) {
	pm := fallbackPricingManager(t)
	const files, chunks = 1000, 2
	totalGB := files * 64.0 / (1024 * 1024)
	cmp, err := pm.EstimateWithComparison(context.Background(), files, totalGB, config.StorageClassStandardIA, "us-east-1", chunks)
	require.NoError(t, err)
	price := pricingfallback.StoragePrice(config.StorageClassStandardIA)
	assert.InDelta(t, files*128.0/(1024*1024)*price, cmp.NaiveUploadCost.StorageCost, 1e-12, "the files at the least")
	assert.InDelta(t, (totalGB+128.0/(1024*1024))*price, cmp.ChunkedUploadCost.StorageCost, 1e-12, "the chunks at the most")
}
