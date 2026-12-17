package costs

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// advice2506 is the advice to migrate that a negligible saving doesn't call
// for.
var advice2506 = []string{"CRITICAL", "HIGH:", "MEDIUM:", "ROI", "PRIMARY SAVINGS", "IDEAL CANDIDATE", "WORKLOAD",
	"FIT", "MIGRATION", "ZERO DOWNTIME"}

// assertNoAdvice2506 asserts recs give none of the advice to migrate.
func assertNoAdvice2506(t *testing.T, recs string) {
	t.Helper()
	for _, advice := range advice2506 {
		assert.NotContains(t, recs, advice)
	}
}

// TestAnalyzeStats_SaysANegligibleSavingIsOne pins #2506's cases. A
// STANDARD bucket of large objects saves a fraction of a cent a month by
// chunking, which pays the migration back in centuries, and analyze still
// advised migrating: "MIGRATION: Dataset size supports quick migration",
// "ZERO DOWNTIME", and "LARGE FILES WORKLOAD … chunking still reduces
// monitoring fees", which STANDARD doesn't charge. A saving under a cent a
// month is negligible, and gets no advice to migrate.
func TestAnalyzeStats_SaysANegligibleSavingIsOne(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stats *s3.BucketStats
	}{
		{"1,000 objects of 1 GiB", bucketOf(tier{types.ObjectStorageClassStandard, 1000, 1000 * gib})},
		{"15 objects of 1.2 TiB", bucketOf(tier{types.ObjectStorageClassStandard, 15, 15 * 1229 * gib})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.stats.LargeFiles, tc.stats.HugeFiles = 0, tc.stats.ObjectCount
			res, err := awsAnalyzer(NewOfflineCalculator("us-east-1")).analyzeStats(context.Background(), tc.stats)
			require.NoError(t, err)
			require.Positive(t, res.Savings.MonthlySavings, "the fixture saves something")
			require.Less(t, res.Savings.MonthlySavings, 0.01, "the fixture saves under a cent a month")
			recs := strings.Join(res.Recommendations, "\n")
			assert.Contains(t, recs, "NEGLIGIBLE SAVING: under $0.01/month, paying back the $")
			assert.Contains(t, recs, "years, so migrating isn't recommended on cost")
			assertOneNegligible2506(t, recs)
			assertNoAdvice2506(t, recs)
		})
	}
}

// TestGenerateRecommendations_SaysASlowPaybackIsNegligible: a saving that
// takes over paybackHorizonMonths to pay the migration back is negligible
// too, at the horizon it isn't, and under a bound (#2469) the saving is the
// least it can be and the payback the longest, rounded so (#2502).
func TestGenerateRecommendations_SaysASlowPaybackIsNegligible(t *testing.T) {
	a := NewS3Analyzer(NewCalculator("us-east-1"), nil, "us-east-1")
	stats := &s3.BucketStats{ObjectCount: 2_000_000, TotalSize: 1 << 30, SmallFiles: 2_000_000, AverageSize: 512}
	migration := &MigrationCostEstimate{TotalCost: 2000}
	recs := func(saved, paybackDays float64, bounded bool) string {
		s := &SavingsAnalysis{MonthlySavings: saved, SavingsPercentage: 30, MonitoringFeeSavings: saved, PaybackPeriodDays: paybackDays}
		return strings.Join(a.generateRecommendations(stats, s, migration, saved/0.3, bounded), "\n")
	}

	slow := recs(100, 601, false)
	assert.Contains(t, slow, "NEGLIGIBLE SAVING: $100.00/month pays back the $2000.00 migration in 20.0 months, over the 12-month horizon, so migrating isn't recommended on cost")
	assertOneNegligible2506(t, slow)
	assertNoAdvice2506(t, slow)

	slow = recs(100.006, 601, true)
	assert.Contains(t, slow, "NEGLIGIBLE SAVING SHOWN: at least $100.00/month pays back the $2000.00 migration in at most 20.1 months, over the 12-month horizon, so migrating isn't recommended on these figures")
	assertOneNegligible2506(t, slow)
	assertNoAdvice2506(t, slow)

	slow = recs(0.004, 17, true)
	assert.Contains(t, slow, "NEGLIGIBLE SAVING SHOWN: the least it can save is under $0.01/month, paying back the $2000.00 migration in at most 17 days, so migrating isn't recommended on these figures")
	assertOneNegligible2506(t, slow)
	assertNoAdvice2506(t, slow)

	slow = recs(0.0001, 170_800, false)
	assert.Contains(t, slow, "NEGLIGIBLE SAVING: under $0.01/month, paying back the $2000.00 migration in 468 years, so migrating isn't recommended on cost")
	assertOneNegligible2506(t, slow)

	for _, days := range []float64{29, 360} {
		material := recs(100, days, false)
		assert.NotContains(t, material, "NEGLIGIBLE", "a payback of %v days is within the horizon", days)
		assert.Contains(t, material, "MIGRATION")
		assert.Contains(t, material, "MEDIUM: Moderate savings available: $100.00/month")
	}
}

// TestGenerateRecommendations_SaysWhatTheFeesSaveBeyondTheTotal pins
// #2506's second item. The fee line said "monitoring fees, $X/month of the
// savings" when the fees' saving was over 80% of the total, and X was over
// the total when the rest costs more after migrating: a share larger than
// the whole. It says what the fees save and what the rest costs then. Under
// a bound the fees' saving is the least it can be, rounded down, and what
// the rest costs more the most, rounded up (#2502): each part's saving is
// the least it can be.
func TestGenerateRecommendations_SaysWhatTheFeesSaveBeyondTheTotal(t *testing.T) {
	a := NewS3Analyzer(NewCalculator("us-east-1"), nil, "us-east-1")
	stats := &s3.BucketStats{ObjectCount: 1000, TotalSize: 1 << 30, AverageSize: 1 << 20}
	migration := &MigrationCostEstimate{TotalCost: 0.5}
	recs := func(saved, fees float64, bounded bool) string {
		s := &SavingsAnalysis{MonthlySavings: saved, SavingsPercentage: 25, MonitoringFeeSavings: fees, PaybackPeriodDays: 5}
		return strings.Join(a.generateRecommendations(stats, s, migration, saved*4, bounded), "\n")
	}
	assert.Contains(t, recs(1, 5, false), "PRIMARY SAVINGS: INTELLIGENT_TIERING monitoring fees save $5.00/month; the rest costs $4.00/month more")
	assert.Contains(t, recs(1.004, 5.006, true), "PRIMARY SAVINGS: INTELLIGENT_TIERING monitoring fees save at least $5.00/month; the rest costs at most $4.01/month more")
	for _, bounded := range []bool{false, true} {
		assert.NotContains(t, recs(1, 5, bounded), "of the savings")
	}
	// Within the total, the fees' saving is a share of it.
	assert.Contains(t, recs(10, 9, false), "PRIMARY SAVINGS: INTELLIGENT_TIERING monitoring fees, $9.00/month of the savings")
}

// TestGenerateRecommendations_SaysTheLargeFilesSaveFeesOnlyWhenTheyDo pins
// a line #2506's cases showed: "LARGE FILES WORKLOAD … chunking still
// reduces monitoring fees" was said of any bucket of large files, a
// STANDARD one included, which pays none.
func TestGenerateRecommendations_SaysTheLargeFilesSaveFeesOnlyWhenTheyDo(t *testing.T) {
	a := NewS3Analyzer(NewCalculator("us-east-1"), nil, "us-east-1")
	stats := &s3.BucketStats{ObjectCount: 1000, TotalSize: 1000 << 30, AverageSize: 1 << 30, HugeFiles: 1000}
	migration := &MigrationCostEstimate{TotalCost: 0.5}
	for fees, want := range map[float64]string{
		0:   "LARGE FILES WORKLOAD: 100% of files >100MB - chunking still reduces the object count",
		0.5: "LARGE FILES WORKLOAD: 100% of files >100MB - chunking still reduces monitoring fees",
	} {
		s := &SavingsAnalysis{MonthlySavings: 2, SavingsPercentage: 25, MonitoringFeeSavings: fees, PaybackPeriodDays: 5}
		assert.Contains(t, strings.Join(a.generateRecommendations(stats, s, migration, 8, false), "\n"), want)
	}
}
