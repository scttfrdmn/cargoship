package costs

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// assertOneNegligible2506 asserts recs say a saving is negligible once
// (#2519's review, N3): each branch returns its line, and one that didn't
// would fall through to another's.
func assertOneNegligible2506(t *testing.T, recs string) {
	t.Helper()
	assert.Equal(t, 1, strings.Count(recs, "NEGLIGIBLE"), "one NEGLIGIBLE line:\n%s", recs)
}

// TestGenerateRecommendations_GatesOnTheFiguresShown pins #2519's review,
// N1 and N2. The gate tested the raw figures, and analyze's table shows them
// rounded: the saving to the cent, to the nearest or, under a bound, down;
// and the payback to a tenth of a month, to the nearest or, under a bound,
// up. So a saving of $0.005 up to $0.01 showed "Monthly Savings: $0.01"
// beside "NEGLIGIBLE SAVING: under $0.01/month", and a payback of 361 days
// "12.0 months, over the 12-month horizon". The gate tests the figures as
// shown.
func TestGenerateRecommendations_GatesOnTheFiguresShown(t *testing.T) {
	a := NewS3Analyzer(NewCalculator("us-east-1"), nil, "us-east-1")
	stats := &s3.BucketStats{ObjectCount: 2_000_000, TotalSize: 1 << 30, SmallFiles: 2_000_000, AverageSize: 512}
	recs := func(saved, paybackDays, migration float64, bounded bool) string {
		s := &SavingsAnalysis{MonthlySavings: saved, SavingsPercentage: 30, MonitoringFeeSavings: saved, PaybackPeriodDays: paybackDays}
		return strings.Join(a.generateRecommendations(stats, s, &MigrationCostEstimate{TotalCost: migration}, saved/0.3, bounded), "\n")
	}

	t.Run("the cent", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			saved   float64
			bounded bool
			want    string // "" for no NEGLIGIBLE line
		}{
			{"shows $0.00", 0.0049, false, "NEGLIGIBLE SAVING: under $0.01/month, paying back the $0.01 migration in 2 days"},
			{"shows $0.01", 0.005, false, ""},
			{"shows $0.01, under a cent", 0.0099, false, ""},
			{"a cent", 0.01, false, ""},
			{"a bound, shows $0.00", 0.0099, true, "NEGLIGIBLE SAVING SHOWN: the least it can save is under $0.01/month"},
			{"a bound, a cent", 0.01, true, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := recs(tc.saved, 2, 0.01, tc.bounded)
				if tc.want == "" {
					assert.NotContains(t, got, "NEGLIGIBLE", "the table shows $0.01 a month")
					return
				}
				assert.Contains(t, got, tc.want)
				assertOneNegligible2506(t, got)
				assertNoAdvice2506(t, got)
			})
		}
	})

	t.Run("the horizon", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			days    float64
			bounded bool
			want    string
		}{
			{"12.0 months", 361, false, ""},
			{"12.1 months", 362, false, "NEGLIGIBLE SAVING: $100.00/month pays back the $2000.00 migration in 12.1 months, over the 12-month horizon"},
			{"a bound, 12.0 months", 360, true, ""},
			{"a bound, 12.1 months", 360.5, true, "NEGLIGIBLE SAVING SHOWN: at least $100.00/month pays back the $2000.00 migration in at most 12.1 months, over the 12-month horizon"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := recs(100, tc.days, 2000, tc.bounded)
				if tc.want == "" {
					assert.NotContains(t, got, "NEGLIGIBLE", "the table shows 12.0 months")
					assert.Contains(t, got, "MEDIUM: Moderate savings available")
					return
				}
				assert.Contains(t, got, tc.want)
				assertOneNegligible2506(t, got)
				assertNoAdvice2506(t, got)
			})
		}
	})
}
