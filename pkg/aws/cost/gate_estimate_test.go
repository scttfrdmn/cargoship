package cost

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #1291: EstimateArchivalCost is the estimate the budget gate checks before an
// upload and the cost recorded after it. It priced the bytes alone: no
// minimum billable object size and no Intelligent-Tiering monitoring fee, both
// of which #1276 added to the comparison estimates only.

// kbToGB converts kilobytes to gigabytes.
const kbToGB = 1.0 / (1024 * 1024)

// modelledObjects is the object count EstimateArchivalCost assumes for sizeGB:
// one object per 100 MB, at least one.
func modelledObjects(sizeGB float64) int {
	return max(1, int(math.Ceil(sizeGB*1024/100)))
}

// billedStorageCost is a month of objects objects totalling sizeGB in class,
// at the table prices, as S3 bills them (pricingfallback.BilledStorageGB): the
// archive classes' 8 KB an object at STANDARD's price (#1528).
func billedStorageCost(class config.StorageClass, objects int, sizeGB float64) float64 {
	b := pricingfallback.BilledStorageGB(class, objects, sizeGB, sizeGB*1024*1024/float64(objects))
	return b.ClassGB*pricingfallback.StoragePrice(class) + b.StandardGB*pricingfallback.StoragePrice(config.StorageClassStandard)
}

func TestEstimateArchivalCost_AppliesObjectRules(t *testing.T) {
	pm := fallbackPricingManager(t)
	for _, class := range pricingfallback.Classes() {
		for _, sizeGB := range []float64{10 * kbToGB, 10} {
			est, err := pm.EstimateArchivalCost(context.Background(), sizeGB, 0, class, "us-east-1")
			require.NoError(t, err)
			objects := modelledObjects(sizeGB)
			avgKB := sizeGB * 1024 * 1024 / float64(objects)
			wantStorage := billedStorageCost(class, objects, sizeGB)
			wantMonitoring := pricingfallback.MonitoringCost(class, objects, avgKB)
			assert.InDelta(t, wantStorage, est.StorageCost, 1e-12, "%s, %.6f GB: storage billed at the class minimum object size", class, sizeGB)
			assert.InDelta(t, wantMonitoring, est.Breakdown.ServiceBreakdown["monitoring"], 1e-12, "%s, %.6f GB: monitoring fee", class, sizeGB)
			assert.InDelta(t, est.StorageCost+est.RequestCost+est.DataTransferCost+wantMonitoring, est.TotalCost, 1e-12,
				"%s, %.6f GB: the total is its parts", class, sizeGB)
		}
	}
}

// TestRecordedUploadCost_AppliesObjectRules: the spend recorded for a finished
// upload comes from the same estimate, so it was low too.
func TestRecordedUploadCost_AppliesObjectRules(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	ctx := context.Background()

	// A 10 KB upload to STANDARD_IA is billed as 128 KB.
	require.NoError(t, m.RecordCompletedUpload(ctx, "small", 10*1024, 0, config.StorageClassStandardIA, "us-east-1", "j1", "ia", nil))
	smallGB := 10 * kbToGB
	wantIA := 128*kbToGB*pricingfallback.StoragePrice(config.StorageClassStandardIA) +
		pricingfallback.PutRequestPrice(config.StorageClassStandardIA)/1000
	assert.InDelta(t, wantIA, m.GetReporter().GetProjectCosts("ia"), 1e-12, "recorded spend for %.6f GB in STANDARD_IA", smallGB)

	// 10 GB to INTELLIGENT_TIERING pays the monitoring fee on its objects.
	const tenGB = int64(10) << 30
	require.NoError(t, m.RecordCompletedUpload(ctx, "big", tenGB, 0, config.StorageClassIntelligentTiering, "us-east-1", "j2", "it", nil))
	objects := modelledObjects(10)
	// #1528: each 100 MB object is a multipart upload: a create, two 64 MiB
	// parts and a complete.
	wantIT := 10*pricingfallback.StoragePrice(config.StorageClassIntelligentTiering) +
		float64(objects)*4/1000*pricingfallback.PutRequestPrice(config.StorageClassIntelligentTiering) +
		pricingfallback.MonitoringCost(config.StorageClassIntelligentTiering, objects, 10*1024*1024/float64(objects))
	assert.InDelta(t, wantIT, m.GetReporter().GetProjectCosts("it"), 1e-12, "recorded spend for 10 GB in INTELLIGENT_TIERING")
}

// #1294: with the object count given, each object pays its class's minimum
// size and at least one PUT. A direct-mode upload stores one object per file,
// so 1,000 files of 10 KB were priced as one 10 MB object and one PUT.
func TestEstimateArchivalCost_CountsTheObjectsGiven(t *testing.T) {
	pm := fallbackPricingManager(t)
	ctx := context.Background()
	ia := config.StorageClassStandardIA
	const files = 1000
	sizeGB := files * 10 * kbToGB
	wantStorage := files * 128 * kbToGB * pricingfallback.StoragePrice(ia)
	wantPUTs := files / 1000.0 * pricingfallback.PutRequestPrice(ia)

	est, err := pm.EstimateArchivalCost(ctx, sizeGB, files, ia, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, wantStorage, est.StorageCost, 1e-12, "1,000 objects of 10 KB are billed as 1,000 x 128 KB")
	assert.InDelta(t, wantPUTs, est.RequestCost, 1e-12, "1,000 objects are 1,000 PUTs")
	assert.InDelta(t, wantStorage+wantPUTs, est.TotalCost, 1e-12)

	// 0 keeps the 100 MB model: one 10 MB object, one PUT.
	model, err := pm.EstimateArchivalCost(ctx, sizeGB, 0, ia, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, sizeGB*pricingfallback.StoragePrice(ia), model.StorageCost, 1e-12)
	assert.InDelta(t, pricingfallback.PutRequestPrice(ia)/1000, model.RequestCost, 1e-12)

	// 40 chunks of 256 MB: each a create, four 64 MiB parts and a complete
	// (#1528; it was one PUT per 100 MB).
	chunked, err := pm.EstimateArchivalCost(ctx, 10, 40, config.StorageClassStandard, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, 40*6.0/1000*pricingfallback.PutRequestPrice(config.StorageClassStandard), chunked.RequestCost, 1e-12)
	assert.InDelta(t, 10*pricingfallback.StoragePrice(config.StorageClassStandard), chunked.StorageCost, 1e-12)

	// INTELLIGENT_TIERING's monitoring fee is per object, of the count given.
	it, err := pm.EstimateArchivalCost(ctx, 10, 40, config.StorageClassIntelligentTiering, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, pricingfallback.MonitoringCost(config.StorageClassIntelligentTiering, 40, 10*1024*1024/40.0),
		it.Breakdown.ServiceBreakdown["monitoring"], 1e-12)

	// The recorded cost of a finished upload uses the same count.
	isolateBudgetStore(t)
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.RecordCompletedUpload(ctx, "direct", files*10*1024, files, ia, "us-east-1", "j", "direct", nil))
	assert.InDelta(t, wantStorage+wantPUTs, m.GetReporter().GetProjectCosts("direct"), 1e-12)
	gate, err := m.EstimateOperationCost(ctx, "upload", sizeGB, files, ia, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, wantStorage+wantPUTs, gate.TotalCost, 1e-12, "the gate's estimate")
}

// TestProjectSummary_BreakdownsAddUpToTheTotal: after a trim, a project's
// totals include its carried-forward totals (#1275), which keep no region or
// class. The breakdowns must still add up to the total, so the share each
// line prints is a share of the whole.
func TestProjectSummary_BreakdownsAddUpToTheTotal(t *testing.T) {
	r := NewCostReporter(&config.CostReportingConfig{}, nil, nil, nil)
	at := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	r.SeedCarried(map[string]CarriedTotals{"p": {Records: 3, Cost: 30, SizeGB: 3, First: at, Last: at}})
	r.RecordCost(CostRecord{ProjectID: "p", Region: "us-east-1", StorageClass: "STANDARD", Cost: 10, Timestamp: at.AddDate(0, 1, 0)})

	s, err := r.GetProjectSummary("p")
	require.NoError(t, err)
	require.InDelta(t, 40.0, s.TotalCost, 1e-9)
	sum := func(m map[string]float64) (t float64) {
		for _, v := range m {
			t += v
		}
		return t
	}
	assert.InDelta(t, s.TotalCost, sum(s.ByRegion), 1e-9, "by region: %v", s.ByRegion)
	assert.InDelta(t, s.TotalCost, sum(s.ByStorageClass), 1e-9, "by storage class: %v", s.ByStorageClass)
	assert.InDelta(t, 30.0, s.ByRegion[CarriedForwardKey], 1e-9, "the carried part is labelled")
	assert.InDelta(t, 30.0, s.ByStorageClass[CarriedForwardKey], 1e-9)

	// The grant report's stage breakdown labels the carried part the same way.
	r.RecordCost(CostRecord{ProjectID: "p", DVCStage: "train", Cost: 5, Currency: "USD", Timestamp: at.AddDate(0, 2, 0)})
	rep, err := r.GenerateNSFComplianceReport("p", "NSF-1")
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"train": 5, CarriedForwardKey: 30}, rep.CostByDVCStage)
	assert.Contains(t, FormatComplianceReportText(rep), CarriedForwardKey)
}

// TestPartialHistory_LabelsWhatCarriedTotalsLeaveOut: forecasts, burn-rate
// analyses, period reports and DVC stage summaries are built from the kept
// records' times and attributes, which carried totals don't have. Each says
// when its window reaches into the carried history, and not otherwise.
func TestPartialHistory_LabelsWhatCarriedTotalsLeaveOut(t *testing.T) {
	// The reports and the forecast engine read this clock, not the real one
	// (#1829).
	now := forecastTestNow
	for _, tc := range []struct {
		name string
		last time.Time // the newest carried record
		want bool
	}{
		{"carried history inside every window", now.AddDate(0, 0, -1), true},
		{"carried history before every window", now.AddDate(-1, 0, 0), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewCostReporter(&config.CostReportingConfig{}, nil, nil, nil)
			r.clock = func() time.Time { return now }
			r.SeedCarried(map[string]CarriedTotals{"p": {Records: 5, Cost: 50, First: tc.last.AddDate(0, 0, -1), Last: tc.last}})
			for i := 0; i < 10; i++ {
				r.RecordCost(CostRecord{ProjectID: "p", DVCStage: "train", Cost: 1, Currency: "USD", Timestamp: now.AddDate(0, 0, -i)})
			}

			fe := forecastEngineAtTestNow(r)
			forecast, err := fe.GenerateForecast("p", ForecastModelLinear, 30)
			require.NoError(t, err)
			assert.Equal(t, tc.want, forecast.PartialHistory, "forecast")
			burn, err := fe.AnalyzeBurnRate("", 30)
			require.NoError(t, err)
			assert.Equal(t, tc.want, burn.PartialHistory, "burn rate")

			month, err := r.GenerateProjectReport(context.Background(), "p", "month")
			require.NoError(t, err)
			wantMonth := tc.want && !tc.last.Before(time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()))
			assert.Equal(t, wantMonth, month.PartialHistory, "project report for this month")
			last60 := now.AddDate(0, 0, -60).Format("2006-01-02") + "_to_" + now.Format("2006-01-02")
			all, err := r.GenerateReport(context.Background(), last60)
			require.NoError(t, err)
			assert.Equal(t, tc.want, all.PartialHistory, "report for the last 60 days")

			stage, err := r.QueryCostsByDVCStage("train")
			require.NoError(t, err)
			assert.True(t, stage.PartialHistory, "a stage summary may miss trimmed records whenever any were trimmed")
		})
	}
}
