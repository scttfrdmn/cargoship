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

// TestAnalyzeStats_ClaimsOnlyWhatChunkingSaves pins #2537's advice lines,
// each written apart from the figure it claims, as #2506's LARGE FILES line
// was:
//   - "GREAT FIT … significant monitoring fee savings", and "PERFECT FIT …
//     massive" ones, of any bucket of over 100,000 objects, in STANDARD too,
//     which charges no fee;
//   - "SMALL FILES WORKLOAD … chunking eliminates minimum size penalties" in
//     STANDARD, which bills no minimum size;
//   - "PRIMARY SAVINGS: Minimum object size penalty elimination (small files
//     costing 2-4x more)", its "2-4x" written in.
//
// Each line claims a saving only when chunking saves it, and gives it.
func TestAnalyzeStats_ClaimsOnlyWhatChunkingSaves(t *testing.T) {
	for _, tc := range []struct {
		name          string
		stats         *s3.BucketStats
		want, notWant []string
	}{
		{"STANDARD, 200,000 objects of 4 KiB", bucketOf(tier{types.ObjectStorageClassStandard, 200_000, 200_000 * 4 * kib}),
			[]string{"📦 SMALL FILES WORKLOAD: 100% of files <1MB - chunking reduces the object count"},
			[]string{"FIT", "monitoring fee", "minimum size", "2-4x"}},
		{"STANDARD_IA, 200,000 objects of 4 KiB", bucketOf(tier{types.ObjectStorageClassStandardIa, 200_000, 200_000 * 4 * kib}),
			[]string{
				"📦 PRIMARY SAVINGS: the minimum size penalty, at least $0.29/month of the savings",
				"📦 SMALL FILES WORKLOAD: 100% of files <1MB - chunking saves at least $0.29/month of minimum size penalty",
			},
			[]string{"FIT", "monitoring fee", "2-4x", "eliminat"}},
		{"INTELLIGENT_TIERING, 2,000,000 objects of 1 MiB", bucketOf(tier{types.ObjectStorageClassIntelligentTiering, 2_000_000, 2_000_000 * 1024 * kib}),
			[]string{"🎯 PERFECT FIT: Large object count (2.0M objects) - chunking saves at least $4.50/month of monitoring fees"},
			[]string{"massive", "minimum size", "2-4x"}},
		{"INTELLIGENT_TIERING, 200,000 objects of 1 MiB", bucketOf(tier{types.ObjectStorageClassIntelligentTiering, 200_000, 200_000 * 1024 * kib}),
			[]string{"🎯 GREAT FIT: 200.0K objects - chunking saves at least $0.45/month of monitoring fees"},
			[]string{"significant monitoring", "minimum size", "2-4x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.stats.AverageSize < 1<<20 {
				tc.stats.SmallFiles = tc.stats.ObjectCount
			} else {
				tc.stats.MediumFiles = tc.stats.ObjectCount
			}
			res, err := awsAnalyzer(NewOfflineCalculator("us-east-1")).analyzeStats(context.Background(), tc.stats)
			require.NoError(t, err)
			require.Positive(t, res.Savings.MonthlySavings, "the fixture saves something")
			recs := strings.Join(res.Recommendations, "\n")
			for _, want := range tc.want {
				assert.Contains(t, recs, want)
			}
			for _, notWant := range tc.notWant {
				assert.NotContains(t, recs, notWant)
			}
		})
	}
}

// TestGenerateRecommendations_GivesASavingUnderACent pins #2537's sub-cent
// shares: the fees' share of a total shown as $0.01 read "monitoring fees,
// at least $0.00/month of the savings". A saving under half a cent reads
// "under $0.01", and a least under a cent "at least a fraction of a cent".
func TestGenerateRecommendations_GivesASavingUnderACent(t *testing.T) {
	a := NewS3Analyzer(NewCalculator("us-east-1"), nil, "us-east-1")
	stats := &s3.BucketStats{ObjectCount: 1000, TotalSize: 1 << 30, AverageSize: 1 << 20}
	migration := &MigrationCostEstimate{TotalCost: 0.001}
	recs := func(s *SavingsAnalysis, bounded bool) string {
		s.SavingsPercentage, s.PaybackPeriodDays = 25, 5
		return strings.Join(a.generateRecommendations(stats, s, migration, s.MonthlySavings*4, bounded), "\n")
	}
	for _, tc := range []struct {
		name    string
		savings *SavingsAnalysis
		bounded bool
		want    string
	}{
		{"fees", &SavingsAnalysis{MonthlySavings: 0.006, MonitoringFeeSavings: 0.0049}, false,
			"📊 PRIMARY SAVINGS: INTELLIGENT_TIERING monitoring fees, under $0.01/month of the savings"},
		{"fees, a bound", &SavingsAnalysis{MonthlySavings: 0.0101, MonitoringFeeSavings: 0.0095}, true,
			"📊 PRIMARY SAVINGS: INTELLIGENT_TIERING monitoring fees, at least a fraction of a cent/month of the savings"},
		{"the minimum size penalty", &SavingsAnalysis{MonthlySavings: 0.006, MinimumSizeSavings: 0.004}, false,
			"📦 PRIMARY SAVINGS: the minimum size penalty, under $0.01/month of the savings"},
		{"the minimum size penalty beyond the total", &SavingsAnalysis{MonthlySavings: 0.02, MinimumSizeSavings: 0.05}, false,
			"📦 PRIMARY SAVINGS: the minimum size penalty saves $0.05/month; the rest costs $0.03/month more"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := recs(tc.savings, tc.bounded)
			assert.Contains(t, got, tc.want)
			assert.NotContains(t, got, "$0.00/month")
		})
	}
}

// TestGenerateRecommendations_GivesAFitOnlyForACent pins the FIT lines'
// gate (#2550's review, T1): they appear only when the fees' saving shows
// as a cent or more. That is half a cent to the nearest, and a least of a
// cent under a bound. Without the cent check, a bucket of over 100,000
// objects saving $0.0049 of fees read "GREAT FIT: … chunking saves under
// $0.01/month of monitoring fees".
func TestGenerateRecommendations_GivesAFitOnlyForACent(t *testing.T) {
	a := NewS3Analyzer(NewCalculator("us-east-1"), nil, "us-east-1")
	stats := &s3.BucketStats{ObjectCount: 200_000, TotalSize: 200_000 << 20, AverageSize: 1 << 20}
	migration := &MigrationCostEstimate{TotalCost: 0.5}
	for _, tc := range []struct {
		name    string
		fees    float64
		bounded bool
		want    string // "" for no FIT line
	}{
		{"under half a cent", 0.0049, false, ""},
		{"half a cent", 0.005, false, "🎯 GREAT FIT: 200.0K objects - chunking saves $0.01/month of monitoring fees"},
		{"a bound, under a cent", 0.0095, true, ""},
		{"a bound, a cent", 0.0101, true, "🎯 GREAT FIT: 200.0K objects - chunking saves at least $0.01/month of monitoring fees"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &SavingsAnalysis{MonthlySavings: 1, SavingsPercentage: 25, MonitoringFeeSavings: tc.fees, PaybackPeriodDays: 15}
			got := strings.Join(a.generateRecommendations(stats, s, migration, 4, tc.bounded), "\n")
			if tc.want == "" {
				assert.NotContains(t, got, "FIT")
				return
			}
			assert.Contains(t, got, tc.want)
		})
	}
}
