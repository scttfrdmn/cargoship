package cost

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

const mib = 1 << 20

// bytesToGB converts bytes to the GB (GiB) the estimates take.
func bytesToGB(b float64) float64 { return b / (1 << 30) }

// TestEstimateArchivalCost_ArchiveOverheadOnEveryObject (#1528): S3 adds 40 KB
// to every GLACIER and DEEP_ARCHIVE object, 32 KB billed at the class's price
// and 8 KB at STANDARD's (#1445). The budget gate modelled it as a 40 KB
// minimum at the class's price, so objects of 40 KB or more carried no
// overhead at all, and the 8 KB was priced at the archive rate.
func TestEstimateArchivalCost_ArchiveOverheadOnEveryObject(t *testing.T) {
	pm := fallbackPricingManager(t)
	standard := pricingfallback.StoragePrice(config.StorageClassStandard)
	for _, class := range []config.StorageClass{config.StorageClassGlacier, config.StorageClassDeepArchive} {
		for _, objKB := range []float64{4, 1024} {
			const objects = 1000
			sizeGB := objects * objKB * kbToGB
			billed := pricingfallback.BilledStorageGB(class, objects, sizeGB, objKB)
			want := billed.ClassGB*pricingfallback.StoragePrice(class) + billed.StandardGB*standard

			est, err := pm.EstimateArchivalCost(context.Background(), sizeGB, objects, class, "us-east-1")
			require.NoError(t, err)
			assert.InDelta(t, want, est.StorageCost, 1e-12, "%s, 1,000 objects of %v KB", class, objKB)
			assert.InDelta(t, est.StorageCost, est.StorageCostListNet.ListCost, 1e-12, "no contract: list is net")
			assert.InDelta(t, want-sizeGB*pricingfallback.StoragePrice(class),
				est.Breakdown.StorageBreakdown["minimum_size_penalty"], 1e-12, "%s: the storage billed beyond the data", class)
			assert.Equal(t, pricingfallback.SourceTable,
				est.PriceSources[pricingfallback.ComponentStorage][string(config.StorageClassStandard)],
				"%s: the 8 KB is priced at STANDARD's rate, and says where it came from", class)
		}
	}
}

// TestEstimateArchivalCost_MultipartRequests (#1528): the gate counted one PUT
// per 100 MB. CargoShip sends an object of 16 MiB or more as a multipart
// upload in 64 MiB parts, each a request, with a CreateMultipartUpload and a
// CompleteMultipartUpload; a smaller object is one PutObject. DEEP_ARCHIVE
// bills the Create and the parts at a tenth of its PUT.
func TestEstimateArchivalCost_MultipartRequests(t *testing.T) {
	put := pricingfallback.PutRequestPrice
	gdaPart := pricingfallback.PartRequestPrice(config.StorageClassDeepArchive)
	tests := []struct {
		name    string
		class   config.StorageClass
		bytes   float64
		objects int64
		want    float64 // USD
	}{
		{"one 400 MiB chunk: create, 7 parts, complete", config.StorageClassStandard, 400 * mib, 1,
			9 * put(config.StorageClassStandard) / 1000},
		{"a 20 MiB chunk is multipart too", config.StorageClassStandardIA, 20 * mib, 1,
			3 * put(config.StorageClassStandardIA) / 1000},
		{"1,000 files of 1 MiB, direct: a PUT each", config.StorageClassStandard, 1000 * mib, 1000,
			1000 * put(config.StorageClassStandard) / 1000},
		{"DEEP_ARCHIVE: complete at the PUT price, create and parts at the part price",
			config.StorageClassDeepArchive, 400 * mib, 1,
			1*put(config.StorageClassDeepArchive)/1000 + 8*gdaPart/1000},
		{"DEEP_ARCHIVE, small objects: a PUT each", config.StorageClassDeepArchive, 1000 * mib, 1000,
			1000 * put(config.StorageClassDeepArchive) / 1000},
		{"GLACIER: no part price apart in any recording, so PUTs", config.StorageClassGlacier, 400 * mib, 1,
			9 * put(config.StorageClassGlacier) / 1000},
	}
	pm := fallbackPricingManager(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			est, err := pm.EstimateArchivalCost(context.Background(), bytesToGB(tt.bytes), tt.objects, tt.class, "us-east-1")
			require.NoError(t, err)
			assert.InDelta(t, tt.want, est.RequestCost, 1e-12)
			assert.InDelta(t, est.StorageCost+est.RequestCost+est.DataTransferCost+est.MonitoringCostListNet.NetCost,
				est.TotalCost, 1e-12, "the total is its parts")
		})
	}
}
