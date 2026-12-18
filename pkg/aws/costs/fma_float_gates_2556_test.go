package costs

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
