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
// #2469: given totals alone, the files are charged it on as few of them as
// can be 128 KB or more, so the comparison never claims more savings than S3
// would give: 10,000 files of 1 MiB in all can be one of 10,000 MiB less the
// rest, each under 128 KB. They were charged as 10,000.
func TestEstimateWithComparison_MonitoringOnlyFor128KBObjects(t *testing.T) {
	calc := NewCalculator("us-east-1")
	const files = 10000
	for _, tc := range []struct {
		avgKB          float64
		wantMonitoring float64
	}{
		{1024, 1.0 / 1000 * 0.0025},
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

// TestEstimateWithComparisonForChunks_BillsTheChunksMinimumAtItsMost pins
// #2469 for the 128 KB minimum. Given totals alone, the chunks were billed
// it by their average size: 2 chunks of 62.5 MiB in all average far over
// 128 KB, so they were billed at their size. Either can be all but empty,
// and billed at 128 KB, so CargoShip's side is billed the most S3 can bill
// it, its size and 128 KB more, and the files' side the least, the minimum
// on their average: 1,000 files of 64 KB at 128 KB each.
func TestEstimateWithComparisonForChunks_BillsTheChunksMinimumAtItsMost(t *testing.T) {
	calc := NewOfflineCalculator("us-east-1")
	const files, chunks = 1000, 2
	totalGB := files * 64.0 / (1024 * 1024)
	cmp, err := calc.EstimateWithComparisonForChunks(context.Background(), files, chunks, totalGB, config.StorageClassStandardIA)
	if err != nil {
		t.Fatal(err)
	}
	price := pricingfallback.StoragePrice(config.StorageClassStandardIA)
	if got, want := cmp.NaiveUploadCost.TotalMonthlyCost, files*128.0/(1024*1024)*price; !near(got, want) {
		t.Errorf("the files: $%v a month, want $%v, at the least S3 bills them", got, want)
	}
	if got, want := cmp.ChunkedUploadCost.TotalMonthlyCost, (totalGB+128.0/(1024*1024))*price; !near(got, want) {
		t.Errorf("the chunks: $%v a month, want $%v, at the most S3 bills them", got, want)
	}
}

func near(a, b float64) bool {
	d := a - b
	return d < 1e-12 && d > -1e-12
}
