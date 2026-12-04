package costs

import (
	"context"
	"encoding/json"
	"math"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestArchiveOverhead_AddedToEveryObject pins #1445: S3 adds 40 KB to every
// GLACIER and DEEP_ARCHIVE object, 8 KB billed at STANDARD's rate and 32 KB at
// the class's. It was modelled as a 40 KB minimum at the class's rate, so
// 1,000 DEEP_ARCHIVE objects of 4 KB came to $0.000038 a month where AWS bills
// about $0.00021, and objects of 40 KB or more carried no overhead at all.
func TestArchiveOverhead_AddedToEveryObject(t *testing.T) {
	const objects = 1000
	const kbPerGB = 1024 * 1024
	tests := []struct {
		name  string
		class config.StorageClass
		objKB float64
	}{
		{"DEEP_ARCHIVE, 4 KB objects", config.StorageClassDeepArchive, 4},
		{"DEEP_ARCHIVE, 1 MB objects", config.StorageClassDeepArchive, 1024},
		{"GLACIER, 4 KB objects", config.StorageClassGlacier, 4},
		{"GLACIER, 100 KB objects", config.StorageClassGlacier, 100},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			sizeGB := objects * tt.objKB / kbPerGB
			want := (sizeGB+objects*32.0/kbPerGB)*pricingfallback.StoragePrice(tt.class) +
				objects*8.0/kbPerGB*pricingfallback.StoragePrice(config.StorageClassStandard)

			// estimate --show-comparison: a naive upload stores one object a file.
			est, err := NewOfflineCalculator("us-east-1").EstimateWithComparison(ctx, objects, sizeGB, tt.class)
			if err != nil {
				t.Fatal(err)
			}
			if got := est.NaiveUploadCost.TotalMonthlyCost; !closeTo(got, want) {
				t.Errorf("estimate, naive upload: $%.9f a month, want $%.9f", got, want)
			}

			// analyze: the bucket's objects as they are stored.
			stats := bucketOf(tier{types.ObjectStorageClass(tt.class), objects, int64(objects * tt.objKB * float64(kib))})
			cur, err := awsAnalyzer(NewOfflineCalculator("us-east-1")).calculateCurrentCosts(ctx, stats)
			if err != nil {
				t.Fatal(err)
			}
			if !closeTo(cur.StorageCost, want) {
				t.Errorf("analyze, current storage: $%.9f a month, want $%.9f", cur.StorageCost, want)
			}
		})
	}

	// The issue's example, in dollars.
	est, err := NewOfflineCalculator("us-east-1").EstimateWithComparison(context.Background(), objects, objects*4.0/kbPerGB, config.StorageClassDeepArchive)
	if err != nil {
		t.Fatal(err)
	}
	if got := est.NaiveUploadCost.TotalMonthlyCost; math.Abs(got-0.00021) > 0.000005 {
		t.Errorf("1,000 DEEP_ARCHIVE objects of 4 KB: $%.6f a month, want about $0.00021", got)
	}
}

// TestEstimateWithComparison_NoFiles: no files, no NaN. The average file size
// was 0/0, which JSON can't encode (#1445).
func TestEstimateWithComparison_NoFiles(t *testing.T) {
	est, err := NewOfflineCalculator("us-east-1").EstimateWithComparison(context.Background(), 0, 0, config.StorageClassStandard)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := json.Marshal(est); err != nil {
		t.Errorf("an estimate of no files doesn't encode: %v", err)
	}
}
