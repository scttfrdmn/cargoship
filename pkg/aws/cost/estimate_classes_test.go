package cost

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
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
// INTELLIGENT_TIERING objects of at least 128 KB pay the monitoring fee.
func TestEstimateWithComparison_TotalIsItsParts(t *testing.T) {
	pm := fallbackPricingManager(t)
	const files, chunks = 10000, 10
	for class := range minBillableKB {
		for _, avgKB := range []float64{1024, 64} {
			totalGB := files * avgKB / (1024 * 1024)
			cmp, err := pm.EstimateWithComparison(context.Background(), files, totalGB, class, "us-east-1", chunks)
			require.NoError(t, err)
			for _, e := range []struct {
				name    string
				est     *CostEstimate
				objects int
				objKB   float64
			}{
				{"naive", cmp.NaiveUploadCost, files, avgKB},
				{"chunked", cmp.ChunkedUploadCost, chunks, totalGB * 1024 * 1024 / chunks},
			} {
				monitoring := e.est.Breakdown.ServiceBreakdown["monitoring"]
				want := 0.0
				if class == config.StorageClassIntelligentTiering && e.objKB >= 128 {
					want = float64(e.objects) / 1000 * 0.0025
				}
				assert.InDelta(t, want, monitoring, 1e-12, "%s %s, %.0f KB objects: monitoring fee", class, e.name, e.objKB)
				assert.InDelta(t, e.est.StorageCost+e.est.RequestCost+e.est.DataTransferCost+monitoring, e.est.TotalCost, 1e-12,
					"%s %s, %.0f KB objects: the total is its parts", class, e.name, e.objKB)
			}
		}
	}
}
