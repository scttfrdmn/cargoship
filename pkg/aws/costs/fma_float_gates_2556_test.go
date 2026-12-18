package costs

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// TestGenerateRecommendations_LargeFilesOnlyOverHalf pins #2556's first
// gate: "LARGE FILES WORKLOAD" is for a bucket of which over half the
// objects are over 100 MB. The gate summed two percentages, each a
// division times 100, and arm64 fuses one multiplication into the sum,
// rounding once where amd64 rounds twice, so a bucket of exactly half read
// over half on one architecture or the other, or on both. Half is a count:
// the gate compares counts.
func TestGenerateRecommendations_LargeFilesOnlyOverHalf(t *testing.T) {
	a := NewS3Analyzer(NewCalculator("us-east-1"), nil, "us-east-1")
	for _, tc := range []struct {
		name                 string
		objects, large, huge int64
		want                 bool
	}{
		// The rows of exactly half. Which of them read over half depends on
		// the operand the compiler fuses; with go1.27 on arm64 it is the
		// large files' multiplication.
		{"12 objects, 5 large and 1 huge: half", 12, 5, 1, false},
		{"22 objects, 2 large and 9 huge: half, over it on both architectures", 22, 2, 9, false},
		{"12 objects, 1 large and 5 huge: half, over it on arm64", 12, 1, 5, false},
		{"24 objects, 2 large and 10 huge: half, over it on arm64", 24, 2, 10, false},
		{"36 objects, 3 large and 15 huge: half, over it on arm64", 36, 3, 15, false},
		{"22 objects, 9 large and 2 huge: half, over it on amd64", 22, 9, 2, false},
		{"just under half", 13, 1, 5, false},
		{"just over half", 13, 1, 6, true},
		{"all of them", 4, 2, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stats := &s3.BucketStats{ObjectCount: tc.objects, TotalSize: 1 << 30, AverageSize: 1 << 20,
				LargeFiles: tc.large, HugeFiles: tc.huge}
			s := &SavingsAnalysis{MonthlySavings: 2, SavingsPercentage: 25, PaybackPeriodDays: 5}
			recs := strings.Join(a.generateRecommendations(stats, s, &MigrationCostEstimate{TotalCost: 0.5}, 8, false), "\n")
			assert.Equal(t, tc.want, strings.Contains(recs, "LARGE FILES WORKLOAD"), recs)
		})
	}
}

// TestGenerateRecommendations_GiveTheLargeFilesShareAsItIs pins the share
// the LARGE FILES WORKLOAD line prints, one division since #2556's fix: a
// share of exactly k.5% is printed as %.0f rounds it, half to even. The two
// percentages' sum was a little under or over it on every architecture.
func TestGenerateRecommendations_GiveTheLargeFilesShareAsItIs(t *testing.T) {
	a := NewS3Analyzer(NewCalculator("us-east-1"), nil, "us-east-1")
	for _, tc := range []struct {
		objects, large, huge int64
		want                 string
	}{
		{40, 0, 23, "58%"}, // 57.5%: it printed 57%
		{24, 5, 10, "62%"}, // 62.5%: it printed 63%
		{24, 2, 19, "88%"}, // 87.5%: it printed 87%
	} {
		t.Run(fmt.Sprintf("%d of %d", tc.large+tc.huge, tc.objects), func(t *testing.T) {
			stats := &s3.BucketStats{ObjectCount: tc.objects, TotalSize: 1 << 30, AverageSize: 1 << 20,
				LargeFiles: tc.large, HugeFiles: tc.huge}
			s := &SavingsAnalysis{MonthlySavings: 2, SavingsPercentage: 25, PaybackPeriodDays: 5}
			recs := strings.Join(a.generateRecommendations(stats, s, &MigrationCostEstimate{TotalCost: 0.5}, 8, false), "\n")
			assert.Contains(t, recs, "LARGE FILES WORKLOAD: "+tc.want+" of files >100MB", recs)
		})
	}
}

// TestAnalyzeStats_AProviderSavesNoStorageItDoesntSave pins an arm64 site
// #2556's search found: an S3-compatible provider bills chunks as it bills
// the objects, so a bucket in more than one storage class saves no storage
// by being chunked. The projected storage fused each class's
// multiplication into the sum, and the current storage didn't, so on arm64
// a Wasabi bucket in three classes saved 2e-16 a month of minimum size
// penalty, Wasabi having none, or lost as much.
func TestAnalyzeStats_AProviderSavesNoStorageItDoesntSave(t *testing.T) {
	for _, provider := range []StorageProvider{ProviderWasabi, ProviderBackblazeB2} {
		a := NewS3AnalyzerWithProvider(NewOfflineCalculator("us-east-1"), nil, "us-east-1", provider)
		for i := int64(1); i <= 64; i++ {
			sizes := map[types.ObjectStorageClass]int64{
				types.ObjectStorageClassStandard:   i * 7919 << 20,
				types.ObjectStorageClassStandardIa: i * 104729 << 10,
				types.ObjectStorageClassGlacier:    i * 3 << 30,
			}
			counts := map[types.ObjectStorageClass]int64{
				types.ObjectStorageClassStandard:   3 * i,
				types.ObjectStorageClassStandardIa: 5 * i,
				types.ObjectStorageClassGlacier:    i,
			}
			var bytes, objects int64
			for class := range sizes {
				bytes += sizes[class]
				objects += counts[class]
			}
			stats := &s3.BucketStats{ObjectCount: objects, TotalSize: bytes, AverageSize: float64(bytes) / float64(objects),
				StorageClassSizes: sizes, StorageClassCounts: counts, MediumFiles: objects}
			t.Run(fmt.Sprintf("%s/%d", provider, i), func(t *testing.T) {
				r, err := a.analyzeStats(context.Background(), stats)
				require.NoError(t, err)
				assert.Zero(t, r.Savings.MinimumSizeSavings, "the storage chunking saves")
				if provider == ProviderWasabi {
					// Wasabi charges nothing for requests: nothing is saved.
					assert.Zero(t, r.Savings.MonthlySavings, "the monthly saving")
				}
			})
		}
	}
}

// TestEstimateRecommendations_SayOverOnlyOfOver pins #2556's review (L3):
// the comparison's recommendations say "saves >75%" (or 50 or 25) and give
// the first-year savings over $100 (or call them significant over $1,000)
// only of more. The first year's cost and saving are each 12 months and
// the upload, and Go may fuse the multiplication into the sum, so a saving
// of exactly 75% read 75.000000000000014% on arm64 and 75% on amd64, or the
// reverse, and a saving of exactly $100 read $100.00000000000001. The
// prices are overrides, so the figures are exact to the cent.
func TestEstimateRecommendations_SayOverOnlyOfOver(t *testing.T) {
	calculator := func(class config.StorageClass, storage float64, put *float64) *Calculator {
		return NewOfflineCalculator("us-east-1").WithContract(pricing.NewContract(&config.PricingConfig{
			PriceOverrides: map[config.StorageClass]config.PriceOverride{class: {StoragePerGBMonth: &storage, PutPer1000: put}}}))
	}
	t.Run("the share", func(t *testing.T) {
		// 1 GiB in STANDARD at the override, a PUT at $0.005 a thousand.
		for _, tc := range []struct {
			name           string
			files, chunks  int
			storage, share float64
		}{
			{"75% of it, over on arm64", 2000, 293, 0.000115, 75},
			{"75% of it, over on amd64", 2000, 401, 0.000055, 75},
			{"50% of it, over on arm64", 1000, 134, 0.000305, 50},
			{"50% of it, over on amd64", 1000, 86, 0.000345, 50},
			{"25% of it, over on arm64", 1000, 69, 0.001135, 25},
			{"25% of it, over on amd64", 1000, 381, 0.000615, 25},
		} {
			t.Run(tc.name, func(t *testing.T) {
				est, err := calculator(config.StorageClassStandard, tc.storage, nil).
					EstimateWithComparisonForChunks(context.Background(), tc.files, tc.chunks, 1, config.StorageClassStandard)
				require.NoError(t, err)
				require.InDelta(t, tc.share, est.SavingsBreakdown.SavingsPercentage, 1e-9)
				recs := strings.Join(est.Recommendations, "\n")
				assert.NotContains(t, recs, fmt.Sprintf("saves >%.0f%%", tc.share), "a share of exactly %.0f%% isn't over it", tc.share)
				if tc.share > 25 {
					assert.Contains(t, recs, fmt.Sprintf("saves >%.0f%%", tc.share-25), "it is over the next one down")
				}
			})
		}
	})
	t.Run("the first year", func(t *testing.T) {
		// 16,384 files of 64 KiB in STANDARD_IA, billed 2 GiB, in one chunk of
		// 1 GiB sent in 18 requests: a GiB-month and 16,366 PUTs saved. The
		// files' sizes aren't given, so the saving is a bound: "at least".
		for _, tc := range []struct {
			name                 string
			storage, put, annual float64
		}{
			{"$100, over on arm64", 8.3000558, 0.0244, 100},
			{"$100, over on amd64", 8.3327878, 0.0004, 100},
			{"$1,000, over on arm64", 83.303329, 0.022, 1000},
			{"$1,000, over on amd64", 83.3286963, 0.0034, 1000},
		} {
			t.Run(tc.name, func(t *testing.T) {
				put := tc.put
				est, err := calculator(config.StorageClassStandardIA, tc.storage, &put).
					EstimateWithComparisonForChunks(context.Background(), 16384, 1, 1, config.StorageClassStandardIA)
				require.NoError(t, err)
				require.InDelta(t, tc.annual, est.SavingsBreakdown.AnnualSavings, 1e-9)
				recs := strings.Join(est.Recommendations, "\n")
				assert.NotContains(t, recs, "significant cost reduction", "exactly $%.0f isn't over $1,000", tc.annual)
				if tc.annual == 100 {
					assert.NotContains(t, recs, "First-year savings", "exactly $100 isn't over it")
				} else {
					assert.Contains(t, recs, "First-year savings: at least $1000.00 - meaningful cost reduction")
				}
			})
		}
	})
}

// TestGenerateRecommendations_SayAShareOverOnlyOfOver is the rule above in
// analyze's recommendations, whose share is the monthly saving over the
// current cost: no fused operation, but a share of exactly 90% read
// 90.000000000000014% on every architecture, and one of exactly 20% read
// 20.000000000000004%, so each took the tier above.
func TestGenerateRecommendations_SayAShareOverOnlyOfOver(t *testing.T) {
	a := NewS3Analyzer(NewCalculator("us-east-1"), nil, "us-east-1")
	stats := &s3.BucketStats{ObjectCount: 1000, TotalSize: 1 << 30, AverageSize: 1 << 20}
	for _, tc := range []struct {
		name               string
		current, projected float64
		notWanted, wanted  string
	}{
		{"exactly 90%", 0.30, 0.03, "CRITICAL", "HIGH"},
		{"exactly 20%", 0.05, 0.04, "MEDIUM", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			savings := a.calculateSavings(&CurrentCostBreakdown{TotalMonthlyCost: tc.current},
				&ProjectedCostBreakdown{TotalMonthlyCost: tc.projected})
			savings.PaybackPeriodDays = 5
			recs := strings.Join(a.generateRecommendations(stats, savings, &MigrationCostEstimate{TotalCost: 0.5}, tc.current, false), "\n")
			assert.NotContains(t, recs, tc.notWanted, recs)
			if tc.wanted != "" {
				assert.Contains(t, recs, tc.wanted, recs)
			}
		})
	}
}
