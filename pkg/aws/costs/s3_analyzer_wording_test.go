package costs

import (
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// TestGenerateRecommendations_NoRegration pins #1300: analyze's
// recommendations said "Re-grate immediately!", "parallel re-gration tool"
// and "re-grate in parallel". The word is "migrate".
func TestGenerateRecommendations_NoRegration(t *testing.T) {
	a := NewS3Analyzer(NewCalculator("us-east-1"), nil, "us-east-1")
	stats := &s3.BucketStats{
		ObjectCount: 2_000_000,
		TotalSize:   2 << 40, // > 1 TB: the large-dataset migration advice
		SmallFiles:  2_000_000,
		AverageSize: 1 << 20,
	}
	// > 90%: the CRITICAL line.
	savings := &SavingsAnalysis{MonthlySavings: 950, SavingsPercentage: 95, PaybackPeriodDays: 0.5}
	recs := a.generateRecommendations(stats, savings, &MigrationCostEstimate{TotalCost: 12}, 1000, false)

	if len(recs) == 0 {
		t.Fatal("no recommendations")
	}
	var critical, migration, zeroDowntime bool
	for _, r := range recs {
		lower := strings.ToLower(r)
		if strings.Contains(lower, "re-grat") || strings.Contains(lower, "regrat") {
			t.Errorf("recommendation uses the non-word %q", r)
		}
		critical = critical || strings.HasPrefix(r, "⚡ CRITICAL")
		migration = migration || strings.Contains(r, "MIGRATION: Large dataset")
		zeroDowntime = zeroDowntime || strings.Contains(r, "ZERO DOWNTIME")
	}
	if !critical || !migration || !zeroDowntime {
		t.Fatalf("expected the CRITICAL, large-dataset MIGRATION and ZERO DOWNTIME lines, got %q", recs)
	}
}
