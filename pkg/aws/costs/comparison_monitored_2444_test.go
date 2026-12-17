package costs

import (
	"context"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestEstimateWithComparisonOfSizes pins #2444: given which of the files and
// of the chunks are under 128 KB, the comparison charges INTELLIGENT_TIERING's
// fee on the others, where it charged all of a side's objects or none by
// their average size. 1,000 files of 4,000 bytes beside 10 of 10,000,000
// average about 101 KiB, so the naive side was charged nothing, and chunking
// appeared to add the fee of its chunks.
func TestEstimateWithComparisonOfSizes(t *testing.T) {
	calc := NewOfflineCalculator("us-east-1")
	const files, chunks = 1010, 4
	totalGB := (1000*4000.0 + 10*10_000_000.0) / (1 << 30)
	fee := func(n float64) float64 { return n * pricingfallback.IntelligentTieringMonitoringFee / 1000 }
	storage := calc.calculateStorageCost(context.Background(), totalGB, config.StorageClassIntelligentTiering)

	sizes := ComparisonSizes{
		Files:  pricingfallback.SmallObjects{Objects: 1000, Bytes: 1000 * 4000},
		Chunks: pricingfallback.SmallObjects{Objects: 1, Bytes: 100_000},
	}
	cmp, err := calc.EstimateWithComparisonOfSizes(context.Background(), files, chunks, totalGB,
		config.StorageClassIntelligentTiering, sizes)
	if err != nil {
		t.Fatal(err)
	}
	if cmp.PerObjectBounded {
		t.Error("PerObjectBounded with each object's size given")
	}
	if got := cmp.NaiveUploadCost.TotalMonthlyCost - storage; !near(got, fee(10)) {
		t.Errorf("naive: monitoring $%v a month, want $%v, on the 10 files of 128 KB or more", got, fee(10))
	}
	if got := cmp.ChunkedUploadCost.TotalMonthlyCost - storage; !near(got, fee(3)) {
		t.Errorf("chunked: monitoring $%v a month, want $%v, on the 3 chunks of 128 KB or more", got, fee(3))
	}
	if got := cmp.SavingsBreakdown.MonitoringCostSaved; !near(got, fee(7)) {
		t.Errorf("monitoring saved $%v, want $%v", got, fee(7))
	}

	// #2469: without the sizes, the files at the least, none of them, as
	// 104,000,000 bytes fit 1,010 objects under 128 KB, and the chunks at
	// the most, each of them.
	bounded, err := calc.EstimateWithComparisonForChunks(context.Background(), files, chunks, totalGB,
		config.StorageClassIntelligentTiering)
	if err != nil {
		t.Fatal(err)
	}
	if got := bounded.SavingsBreakdown.MonitoringCostSaved; !near(got, -fee(chunks)) {
		t.Errorf("without the sizes, monitoring saved $%v, want $%v", got, -fee(chunks))
	}
	if !bounded.PerObjectBounded {
		t.Error("without the sizes, PerObjectBounded isn't set")
	}

	// Another class pays no fee.
	ia, err := calc.EstimateWithComparisonOfSizes(context.Background(), files, chunks, totalGB,
		config.StorageClassStandardIA, sizes)
	if err != nil {
		t.Fatal(err)
	}
	if got := ia.SavingsBreakdown.MonitoringCostSaved; got != 0 {
		t.Errorf("STANDARD_IA: monitoring saved $%v, want 0", got)
	}
}
