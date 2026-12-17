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

// untrue2488 is the advice to migrate that a projection saving nothing
// doesn't call for.
var untrue2488 = []string{"ROI", "Payback", "PRIMARY SAVINGS", "reduction", "FIT", "MIGRATION",
	"migrate in parallel", "IDEAL CANDIDATE", "SMALL FILES WORKLOAD"}

// TestGenerateRecommendations_SavesNothing pins #2488 in analyze's
// recommendations. A projection that costs more has no payback, which the
// analyzer leaves at 0, so it recommended "IMMEDIATE ROI: Payback in 0.0
// hours". Its savings are under 0, so any figure was over 80% of them, and
// it named "INTELLIGENT_TIERING monitoring fee elimination (99.9%
// reduction)" and the minimum object size as the "PRIMARY SAVINGS"; and it
// advised migrating. A migration that saves nothing isn't recommended. That
// 99.9% was written in, not worked out: the line gives the fees' saving now.
func TestGenerateRecommendations_SavesNothing(t *testing.T) {
	a := NewS3Analyzer(NewCalculator("us-east-1"), nil, "us-east-1")
	// Two million small objects: the "PERFECT FIT" and "SMALL FILES" advice.
	stats := &s3.BucketStats{ObjectCount: 2_000_000, TotalSize: 1 << 30, SmallFiles: 2_000_000, AverageSize: 512}
	migration := &MigrationCostEstimate{TotalCost: 0.5}

	for _, tc := range []struct {
		name    string
		savings *SavingsAnalysis
	}{
		{"a projection that costs more", &SavingsAnalysis{MonthlySavings: -1, SavingsPercentage: -10, MonitoringFeeSavings: -0.2}},
		{"a projection that costs the same", &SavingsAnalysis{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for bounded, want := range map[bool]string{
				false: "NO SAVINGS: CargoShip's projection costs no less a month than the bucket does now, so migrating isn't recommended",
				// #2469: the least it can save isn't positive, so it may save.
				true: "NO SAVINGS SHOWN: the least CargoShip's projection can save a month isn't positive, so migrating isn't recommended on these figures",
			} {
				recs := a.generateRecommendations(stats, tc.savings, migration, 10, bounded)
				for _, r := range recs {
					for _, untrue := range untrue2488 {
						assert.NotContains(t, r, untrue)
					}
				}
				assert.Contains(t, strings.Join(recs, "\n"), want)
			}
		})
	}

	saves := &SavingsAnalysis{MonthlySavings: 10, SavingsPercentage: 25, MonitoringFeeSavings: 9, PaybackPeriodDays: 1.5}
	t.Run("a projection that saves", func(t *testing.T) {
		recs := strings.Join(a.generateRecommendations(stats, saves, migration, 40, false), "\n")
		assert.Contains(t, recs, "MEDIUM: Moderate savings available: $10.00/month (25.0% reduction)")
		assert.Contains(t, recs, "FAST ROI: Payback in 2 days")
		assert.Contains(t, recs, "PRIMARY SAVINGS: INTELLIGENT_TIERING monitoring fees, $9.00/month of the savings")
		assert.NotContains(t, recs, "99.9%")
	})
	// #2469: the savings are the least they can be, and the payback the
	// longest.
	t.Run("a projection that saves at least", func(t *testing.T) {
		recs := strings.Join(a.generateRecommendations(stats, saves, migration, 40, true), "\n")
		assert.Contains(t, recs, "MEDIUM: Moderate savings available: at least $10.00/month (at least 25.0% reduction)")
		assert.Contains(t, recs, "FAST ROI: Payback in at most 2 days")
		assert.Contains(t, recs, "PRIMARY SAVINGS: INTELLIGENT_TIERING monitoring fees, at least $9.00/month of the savings")
	})
	// #2502's review: a bound printed to the nearest cent, tenth or day
	// could be over the least or under the most it bounds. A lower bound
	// rounds down and an upper one up.
	t.Run("a bound rounded", func(t *testing.T) {
		near := &SavingsAnalysis{MonthlySavings: 9.186, SavingsPercentage: 25.06, MonitoringFeeSavings: 8.996, PaybackPeriodDays: 1.2}
		current := near.MonthlySavings / near.SavingsPercentage * 100
		recs := strings.Join(a.generateRecommendations(stats, near, migration, current, true), "\n")
		assert.Contains(t, recs, "MEDIUM: Moderate savings available: at least $9.18/month (at least 25.0% reduction)")
		assert.Contains(t, recs, "FAST ROI: Payback in at most 2 days")
		assert.Contains(t, recs, "PRIMARY SAVINGS: INTELLIGENT_TIERING monitoring fees, at least $8.99/month of the savings")
		near.PaybackPeriodDays = 0.5004 // 12.0096 hours
		recs = strings.Join(a.generateRecommendations(stats, near, migration, current, true), "\n")
		assert.Contains(t, recs, "IMMEDIATE ROI: Payback in at most 12.1 hours")
		// Not a bound: to the nearest.
		recs = strings.Join(a.generateRecommendations(stats, near, migration, current, false), "\n")
		assert.Contains(t, recs, "MEDIUM: Moderate savings available: $9.19/month (25.1% reduction)")
		assert.Contains(t, recs, "IMMEDIATE ROI: Payback in 12.0 hours")
	})
}

// TestGenerateRecommendations_GiveTheMonthlySavingsReduction pins #2502's
// round-2 review. A savings tier gave SavingsPercentage, savings over
// today's cost, and analyze's Monthly Savings note 1 - projected / today's:
// the same figure worked two ways, which printed a tenth apart at a .x5.
// $1125.30 of $3720 was "(30.2% reduction)" in the recommendation and
// "(30.3% reduction)" in the note. Both are the note's now.
func TestGenerateRecommendations_GiveTheMonthlySavingsReduction(t *testing.T) {
	a := NewS3Analyzer(NewCalculator("us-east-1"), nil, "us-east-1")
	stats := &s3.BucketStats{ObjectCount: 1000, TotalSize: 1 << 30, AverageSize: 1 << 20}
	current, saved := 3720.0, 1125.30 // variables: the analyzer works them out at run time
	savings := &SavingsAnalysis{MonthlySavings: saved, SavingsPercentage: saved / current * 100, PaybackPeriodDays: 40}
	for _, bounded := range []bool{false, true} {
		note, _ := CostChange(current, current-saved, bounded)
		require.NotEmpty(t, note)
		recs := strings.Join(a.generateRecommendations(stats, savings, &MigrationCostEstimate{TotalCost: 1}, current, bounded), "\n")
		assert.Contains(t, recs, "/month "+note+"\n", "bounded %v", bounded)
	}
}

// TestAnalyzeStats_SaysAProviderSavesNothingAtItsRates pins #2502's review.
// A provider other than AWS bills the chunks as it bills the objects, so
// CargoShip's projection saves nothing at its rates, and every such bucket
// was told "NO SAVINGS ... migrating isn't recommended". CargoShip has no
// rates for a custom provider: its costs are $0 for want of them, so what
// migrating saves isn't known. MinIO's and Wasabi's are rates, but say only
// what it costs: their benefit line, just above, gives other reasons.
func TestAnalyzeStats_SaysAProviderSavesNothingAtItsRates(t *testing.T) {
	stats := bucketOf(tier{types.ObjectStorageClassStandard, 2_000_000, 2_000_000 * 512})
	for _, tc := range []struct {
		provider StorageProvider
		want     string
	}{
		{ProviderCustom, "SAVINGS NOT KNOWN: CargoShip has no rates for this provider, so it can't say what migrating would save"},
		{ProviderMinIO, "NO COST SAVING: at this provider's rates CargoShip's projection costs no less a month than the bucket does now, so cost alone doesn't call for migrating"},
		{ProviderWasabi, "NO COST SAVING: at this provider's rates CargoShip's projection costs no less a month than the bucket does now, so cost alone doesn't call for migrating"},
	} {
		t.Run(string(tc.provider), func(t *testing.T) {
			res, err := NewS3AnalyzerWithProvider(NewOfflineCalculator("us-east-1"), nil, "us-east-1", tc.provider).
				analyzeStats(context.Background(), stats)
			require.NoError(t, err)
			require.LessOrEqual(t, res.Savings.MonthlySavings, 0.0, "the fixture saves nothing at %s's rates", tc.provider)
			recs := strings.Join(res.Recommendations, "\n")
			assert.Contains(t, recs, tc.want)
			assert.NotContains(t, recs, "migrating isn't recommended")
			for _, untrue := range untrue2488 {
				assert.NotContains(t, recs, untrue)
			}
		})
	}
}

// TestAnalyzeStats_RecommendsABoundAsOne pins #2502's review: analyzeStats
// tells the recommendations whether a side is a bound (#2469). An
// INTELLIGENT_TIERING bucket's chunks are billed the most S3 can bill
// them, so its savings are the least they can be and its payback the
// longest. Told they weren't bounds, the recommendations stated them as
// the figures, and no test saw it.
func TestAnalyzeStats_RecommendsABoundAsOne(t *testing.T) {
	stats := bucketOf(tier{types.ObjectStorageClassIntelligentTiering, 1_000_000, 1_000_000 * 200 * kib})
	res, err := awsAnalyzer(NewOfflineCalculator("us-east-1")).analyzeStats(context.Background(), stats)
	require.NoError(t, err)
	require.True(t, res.ProjectedCosts.PerObjectAtMost, "the chunks are billed at their most")
	require.Greater(t, res.Savings.SavingsPercentage, 20.0, "the fixture has a savings tier")
	require.Less(t, res.Savings.PaybackPeriodDays, 30.0, "the fixture has a payback line")
	recs := strings.Join(res.Recommendations, "\n")
	assert.Regexp(t, `(CRITICAL|HIGH|MEDIUM): [^\n]*: at least \$[0-9.]+/month \(at least [0-9.]+% reduction\)`, recs)
	assert.Regexp(t, `ROI: Payback in at most [0-9.]+ (hours|days)`, recs)
}
