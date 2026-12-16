package costs

import (
	"context"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestEstimateWithComparisonMonitored pins #2444: given how many of the
// files and of the chunks INTELLIGENT_TIERING monitors, the comparison
// charges the fee on those, where EstimateWithComparisonForChunks charges
// all of a side's objects or none by their average size. 1,000 files of
// 4 KB beside 10 of 10 MB average about 103 KB, so the naive side was
// charged nothing, and chunking appeared to add the fee of its chunks.
func TestEstimateWithComparisonMonitored(t *testing.T) {
	calc := NewOfflineCalculator("us-east-1")
	const files, chunks = 1010, 4
	totalGB := (1000*4000.0 + 10*10_000_000.0) / (1 << 30)
	fee := func(n float64) float64 { return n * pricingfallback.IntelligentTieringMonitoringFee / 1000 }
	storage := calc.calculateStorageCost(context.Background(), totalGB, config.StorageClassIntelligentTiering)

	cmp, err := calc.EstimateWithComparisonMonitored(context.Background(), files, chunks, totalGB,
		config.StorageClassIntelligentTiering, MonitoredObjects{Files: 10, Chunks: 3})
	if err != nil {
		t.Fatal(err)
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

	// Without the counts, by the average: none of the files, each chunk.
	avg, err := calc.EstimateWithComparisonForChunks(context.Background(), files, chunks, totalGB,
		config.StorageClassIntelligentTiering)
	if err != nil {
		t.Fatal(err)
	}
	if got := avg.SavingsBreakdown.MonitoringCostSaved; !near(got, -fee(chunks)) {
		t.Errorf("by the average, monitoring saved $%v, want $%v", got, -fee(chunks))
	}

	// Another class pays no fee.
	ia, err := calc.EstimateWithComparisonMonitored(context.Background(), files, chunks, totalGB,
		config.StorageClassStandardIA, MonitoredObjects{Files: 10, Chunks: 3})
	if err != nil {
		t.Fatal(err)
	}
	if got := ia.SavingsBreakdown.MonitoringCostSaved; got != 0 {
		t.Errorf("STANDARD_IA: monitoring saved $%v, want 0", got)
	}
}
