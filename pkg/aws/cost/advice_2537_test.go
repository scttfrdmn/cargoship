package cost

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestEstimateWithComparison_ClaimsOnlyWhatChunkingSaves pins #2537 for
// this package's comparison, which no command calls: its advice lines were
// the costs package's before #2503, each written in. "chunking eliminates
// 4x minimum size penalty on archive tiers" was said of small files in any
// class, "2-4x" of any under 128 KB, "reduces PUT requests by 99%" of any
// tree of over 10,000 files, and "reduces monitoring fees by 99.9%" of any
// INTELLIGENT_TIERING tree of over 100,000. Each appears only when chunking
// saves what it names, and names no figure the comparison doesn't give.
func TestEstimateWithComparison_ClaimsOnlyWhatChunkingSaves(t *testing.T) {
	pm := fallbackPricingManager(t)
	written := []string{"4x", "99%", "99.9%", "eliminates"}
	for _, tc := range []struct {
		name          string
		files         int
		avgKB         float64
		class         config.StorageClass
		want, notWant []string
	}{
		{"STANDARD, small files", 50_000, 4, config.StorageClassStandard,
			[]string{"💡 High file count - chunking needs fewer PUT requests, saving on request costs"},
			[]string{"Small files", "monitoring"}},
		{"STANDARD_IA, small files", 50_000, 4, config.StorageClassStandardIA,
			[]string{"💡 Small files (under 128 KB average) - STANDARD_IA bills each object at least 128 KB; chunking stores fewer objects"},
			nil},
		{"DEEP_ARCHIVE, small files", 50_000, 4, config.StorageClassDeepArchive,
			[]string{"💡 Small files (under 128 KB average) - DEEP_ARCHIVE adds 40 KB to each object it stores; chunking adds it to fewer"},
			nil},
		// The files under 128 KB pay no monitoring fee, where the chunks do.
		{"INTELLIGENT_TIERING, small files", 200_000, 4, config.StorageClassIntelligentTiering,
			nil, []string{"monitoring fees", "Small files"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			totalGB := float64(tc.files) * tc.avgKB / (1024 * 1024)
			cmp, err := pm.EstimateWithComparison(context.Background(), tc.files, totalGB, tc.class, "us-east-1", 50)
			require.NoError(t, err)
			got := strings.Join(cmp.Recommendations, "\n")
			for _, want := range tc.want {
				assert.Contains(t, got, want)
			}
			for _, notWant := range append(tc.notWant, written...) {
				assert.NotContains(t, got, notWant)
			}
		})
	}
}

// TestEstimateWithComparison_GivesNoFirstYearAsExact pins #2544's review,
// P3: this comparison is always a bound, and its "First-year savings: $X"
// line gave the least the chunks save as if it were what they save. No
// command shows it; it is gone. 25,000,000 small files save $125 of PUTs.
func TestEstimateWithComparison_GivesNoFirstYearAsExact(t *testing.T) {
	pm := fallbackPricingManager(t)
	const files = 25_000_000
	cmp, err := pm.EstimateWithComparison(context.Background(), files, float64(files)*4/(1024*1024), config.StorageClassStandard, "us-east-1", 2500)
	require.NoError(t, err)
	require.True(t, cmp.PerObjectBounded)
	require.Greater(t, cmp.SavingsBreakdown.AnnualSavings, 100.0, "the case saves over $100 the first year")
	assert.NotContains(t, strings.Join(cmp.Recommendations, "\n"), "First-year savings: $")
}
