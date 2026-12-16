package costs

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// TestS3Analyzer_ChargesTheChunksFeeAtItsMost pins #2469's first item for
// CargoShip's side of analyze. The projected chunks are modelled, so their
// sizes aren't known, and they were charged INTELLIGENT_TIERING's
// monitoring fee by their average size, all of them or none. 92 chunks hold
// the INTELLIGENT_TIERING tier's 10 MiB here, averaging 111 KiB, so none was
// charged; 80 of them can be 128 KiB or more. CargoShip's side is charged the
// most S3 can charge it, so analyze never claims more savings than S3 would
// give.
func TestS3Analyzer_ChargesTheChunksFeeAtItsMost(t *testing.T) {
	stats := bucketOf(
		tier{types.ObjectStorageClassStandard, 100000, 100000 * kib},
		tier{types.ObjectStorageClassIntelligentTiering, 10, 10 * 1024 * kib},
	)
	got, err := awsAnalyzer(NewOfflineCalculator("us-east-1")).calculateProjectedCosts(context.Background(), stats)
	if err != nil {
		t.Fatal(err)
	}
	itBytes := 10 * 1024 * kib
	chunks := int64(float64(got.EstimatedChunks) * float64(itBytes) / float64(stats.TotalSize))
	most := min(chunks, itBytes/(128*kib))
	if chunks != 92 || most != 80 {
		t.Fatalf("the tier's chunks: %d, of which %d can be 128 KiB or more; the test assumes 92 and 80", chunks, most)
	}
	if want := float64(most) / 1000 * pricingfallback.IntelligentTieringMonitoringFee; !closeTo(got.MonitoringFees, want) {
		t.Errorf("the chunks' monitoring fee $%v, want $%v: on the 80 that can be 128 KiB or more", got.MonitoringFees, want)
	}
}

// TestS3Analyzer_ChargesUnsizedObjectsTheLeast pins #2469 for a bucket's
// objects whose sizes the stats don't give, as a scan's do. The bucket's
// side of analyze is charged the least S3 can charge it, so analyze never
// claims more savings than S3 would give: 1,000 INTELLIGENT_TIERING objects
// of 1 MiB in all can be one of all but 128 KiB of each other's bytes and
// 999 smaller ones, so the fee is on one. It was on all 1,000, by their
// average size.
func TestS3Analyzer_ChargesUnsizedObjectsTheLeast(t *testing.T) {
	stats := &s3.BucketStats{
		ObjectCount:        1000,
		TotalSize:          1000 * 1024 * kib,
		StorageClassCounts: map[types.ObjectStorageClass]int64{types.ObjectStorageClassIntelligentTiering: 1000},
		StorageClassSizes:  map[types.ObjectStorageClass]int64{types.ObjectStorageClassIntelligentTiering: 1000 * 1024 * kib},
	}
	got, err := awsAnalyzer(NewOfflineCalculator("us-east-1")).calculateCurrentCosts(context.Background(), stats)
	if err != nil {
		t.Fatal(err)
	}
	if want := 1.0 / 1000 * pricingfallback.IntelligentTieringMonitoringFee; !closeTo(got.MonitoringFees, want) {
		t.Errorf("monitoring $%v, want $%v: on the one object that must be 128 KiB or more", got.MonitoringFees, want)
	}
}
