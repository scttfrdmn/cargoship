package costs

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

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
				recs := a.generateRecommendations(stats, tc.savings, migration, bounded)
				for _, r := range recs {
					for _, untrue := range []string{"ROI", "Payback", "PRIMARY SAVINGS", "reduction", "FIT", "MIGRATION", "migrate in parallel"} {
						assert.NotContains(t, r, untrue)
					}
				}
				assert.Contains(t, strings.Join(recs, "\n"), want)
			}
		})
	}

	saves := &SavingsAnalysis{MonthlySavings: 10, SavingsPercentage: 25, MonitoringFeeSavings: 9, PaybackPeriodDays: 1.5}
	t.Run("a projection that saves", func(t *testing.T) {
		recs := strings.Join(a.generateRecommendations(stats, saves, migration, false), "\n")
		assert.Contains(t, recs, "MEDIUM: Moderate savings available: $10.00/month (25.0% reduction)")
		assert.Contains(t, recs, "FAST ROI: Payback in 2 days")
		assert.Contains(t, recs, "PRIMARY SAVINGS: INTELLIGENT_TIERING monitoring fees, $9.00/month of the savings")
		assert.NotContains(t, recs, "99.9%")
	})
	// #2469: the savings are the least they can be, and the payback the
	// longest.
	t.Run("a projection that saves at least", func(t *testing.T) {
		recs := strings.Join(a.generateRecommendations(stats, saves, migration, true), "\n")
		assert.Contains(t, recs, "MEDIUM: Moderate savings available: at least $10.00/month (at least 25.0% reduction)")
		assert.Contains(t, recs, "FAST ROI: Payback in at most 2 days")
		assert.Contains(t, recs, "PRIMARY SAVINGS: INTELLIGENT_TIERING monitoring fees, at least $9.00/month of the savings")
	})
}
