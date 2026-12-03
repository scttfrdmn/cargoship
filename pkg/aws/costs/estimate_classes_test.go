package costs

import (
	"context"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// #1276: per-class billing rules the `cargoship estimate` comparison applies.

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

func TestCalculateChargedSize_PerClass(t *testing.T) {
	calc := NewCalculator("us-east-1")
	const files = 1000
	gb := func(kb float64) float64 { return files * kb / (1024 * 1024) }
	for class, minKB := range minBillableKB {
		t.Run(string(class), func(t *testing.T) {
			want := gb(10)
			if minKB > 0 {
				want = gb(minKB)
			}
			if got := calc.calculateChargedSize(files, gb(10), class, 10); !near(got, want) {
				t.Errorf("10 KB objects: charged %v GB, want %v (the class minimum)", got, want)
			}
			if got := calc.calculateChargedSize(files, gb(256), class, 256); !near(got, gb(256)) {
				t.Errorf("256 KB objects: charged %v GB, want %v (as they are)", got, gb(256))
			}
		})
	}
}

// TestCalculateGetRequestCost_PerClass: GET prices come from the one fallback
// table and vary by class.
func TestCalculateGetRequestCost_PerClass(t *testing.T) {
	calc := NewCalculator("us-east-1")
	want := map[config.StorageClass]float64{
		config.StorageClassStandard:           0.0004,
		config.StorageClassIntelligentTiering: 0.0004,
		config.StorageClassStandardIA:         0.001,
		config.StorageClassOneZoneIA:          0.001,
		config.StorageClassGlacierIR:          0.01,
		config.StorageClassGlacier:            0.0004,
		config.StorageClassDeepArchive:        0.0004,
	}
	for class, perK := range want {
		if got := calc.calculateGetRequestCost(context.Background(), 1000, class); !near(got, perK) {
			t.Errorf("1,000 GETs in %s: $%v, want $%v", class, got, perK)
		}
		if got, table := calc.calculateGetRequestCost(context.Background(), 1000, class), pricingfallback.RequestPrice("GET", class); !near(got, table) {
			t.Errorf("1,000 GETs in %s: $%v, but the fallback table says $%v", class, got, table)
		}
	}
}

// TestEstimateWithComparison_MonitoringOnlyFor128KBObjects: S3 charges the
// INTELLIGENT_TIERING monitoring fee only for objects of at least 128 KB.
func TestEstimateWithComparison_MonitoringOnlyFor128KBObjects(t *testing.T) {
	calc := NewCalculator("us-east-1")
	const files = 10000
	for _, tc := range []struct {
		avgKB          float64
		wantMonitoring float64
	}{
		{1024, files / 1000 * 0.0025},
		{64, 0},
	} {
		totalGB := files * tc.avgKB / (1024 * 1024)
		cmp, err := calc.EstimateWithComparison(context.Background(), files, totalGB, config.StorageClassIntelligentTiering)
		if err != nil {
			t.Fatal(err)
		}
		storage := calc.calculateStorageCost(context.Background(), totalGB, config.StorageClassIntelligentTiering)
		if got := cmp.NaiveUploadCost.TotalMonthlyCost - storage; !near(got, tc.wantMonitoring) {
			t.Errorf("%.0f KB objects: monitoring $%v a month, want $%v", tc.avgKB, got, tc.wantMonitoring)
		}
	}
}

// TestEstimateWithComparison_ListAtStandardRate: S3 bills a LIST at STANDARD's
// PUT-tier rate whatever the objects' class: "LIST requests for any storage
// class are charged at the same rate as S3 Standard PUT, COPY, and POST
// requests" (the S3 pricing page), metered as STANDARD's Requests-Tier1. #1291
// had priced them at each class's PUT-tier rate, 10x too high for DEEP_ARCHIVE
// (#1397).
func TestEstimateWithComparison_ListAtStandardRate(t *testing.T) {
	calc := NewCalculator("us-east-1")
	const files = 100000 // 100 LISTs naive, the 20-a-month floor chunked
	for _, class := range pricingfallback.Classes() {
		cmp, err := calc.EstimateWithComparison(context.Background(), files, 100, class)
		if err != nil {
			t.Fatal(err)
		}
		saved := cmp.SavingsBreakdown.ListRequestsSaved
		want := float64(saved) / 1000 * pricingfallback.PutRequestPrice(config.StorageClassStandard)
		if got := cmp.SavingsBreakdown.ListRequestCostSaved; !near(got, want) {
			t.Errorf("%s: %d fewer LISTs save $%v, want $%v at STANDARD's PUT-tier rate", class, saved, got, want)
		}
	}
}

func near(a, b float64) bool {
	d := a - b
	return d < 1e-12 && d > -1e-12
}
