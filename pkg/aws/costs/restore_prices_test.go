package costs

import (
	"context"
	"math"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestCalculateRestoreCost_RecordedPrices: the TCO scenarios' restore costs
// use the restore prices in the Price Lists recorded on 2026-12-03 (#1391):
// AmazonS3GlacierDeepArchive's standard restore requests are $0.0001 each
// ($0.10 per 1,000; they were priced at $0.025) and its bulk ones $0.000025
// ($0.025 per 1,000; were $0.0025). AmazonS3's GLACIER bulk restore requests
// are free (were $0.025 per 1,000), and its expedited ones $0.01 each. GLACIER
// bulk retrieval is free (AmazonGlacier Bulk-Retrieval-Bytes; was $0.0025 per
// GB). Per GB, DEEP_ARCHIVE retrieval is $0.02 standard and $0.0025 bulk.
func TestCalculateRestoreCost_RecordedPrices(t *testing.T) {
	tests := []struct {
		class        config.StorageClass
		tier         string
		requestsCost float64 // for 1,000 restore requests
		perGBCost    float64 // for 100 GB
	}{
		{config.StorageClassDeepArchive, "Standard", 0.10, 2.0},
		{config.StorageClassDeepArchive, "Bulk", 0.025, 0.25},
		{config.StorageClassGlacier, "Bulk", 0, 0},
		// $0.05 per 1,000: the S3 pricing page's standard retrieval rate for
		// S3 Glacier Flexible Retrieval (RestoreObject in AmazonS3's offer file);
		// AmazonGlacier's $0.03 is the vault API's.
		{config.StorageClassGlacier, "Standard", 0.05, 1.0},
		{config.StorageClassGlacier, "Expedited", 10.0, 3.0},
	}
	c := NewCalculator("us-east-1")
	for _, tt := range tests {
		got := c.calculateRestoreCost(context.Background(), tt.class, tt.tier, 1000, 100, 0)
		if math.Abs(got.RestoreRequestCost-tt.requestsCost) > 1e-9 {
			t.Errorf("%s %s: 1,000 restore requests cost %v, want %v", tt.class, tt.tier, got.RestoreRequestCost, tt.requestsCost)
		}
		if math.Abs(got.RestorePerGBCost-tt.perGBCost) > 1e-9 {
			t.Errorf("%s %s: retrieving 100 GB costs %v, want %v", tt.class, tt.tier, got.RestorePerGBCost, tt.perGBCost)
		}
	}
}

// TestCalculateRestoreCost_ReadRetrievalFees (#1442): GLACIER_IR, STANDARD_IA
// and ONEZONE_IA are read without a restore, so they bill no restore requests
// and keep no temporary copy, but each GB read bills a retrieval fee: $0.03
// (Retrieval-GIR) and $0.01 (Retrieval-SIA, Retrieval-ZIA).
func TestCalculateRestoreCost_ReadRetrievalFees(t *testing.T) {
	c := NewCalculator("us-east-1")
	for class, perGB := range map[config.StorageClass]float64{
		config.StorageClassGlacierIR:  3.0,
		config.StorageClassStandardIA: 1.0,
		config.StorageClassOneZoneIA:  1.0,
		config.StorageClassStandard:   0,
	} {
		got := c.calculateRestoreCost(context.Background(), class, "Standard", 1000, 100, 7)
		if got.RestoreRequestCost != 0 || got.TemporaryStorageCost != 0 {
			t.Errorf("%s: requests $%v, temporary copy $%v; want neither", class, got.RestoreRequestCost, got.TemporaryStorageCost)
		}
		if math.Abs(got.RestorePerGBCost-perGB) > 1e-9 || math.Abs(got.TotalRestoreCost-perGB) > 1e-9 {
			t.Errorf("%s: reading 100 GB costs $%v (total $%v), want $%v", class, got.RestorePerGBCost, got.TotalRestoreCost, perGB)
		}
	}
}
