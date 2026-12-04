package cost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// recordedPriceLists are the real us-east-1 Price List responses recorded on
// 2026-12-03 (pkg/aws/pricing/testdata, #1277, #1391).
var recordedPriceLists = []string{
	"pricelist-s3-storage-us-east-1.recorded.json",
	"pricelist-s3-transfer-us-east-1.recorded.json",
	"pricelist-s3-api-request-us-east-1.recorded.json",
	"pricelist-s3-deeparchive-us-east-1.recorded.json",
	"pricelist-datatransfer-out-us-east-1.recorded.json",
	"pricelist-glacier-us-east-1.recorded.json",
}

// newRecordedPricingClient serves the recorded price lists, applying each
// query as GetProducts does (fixturePricingClient).
func newRecordedPricingClient(t *testing.T) *fixturePricingClient {
	t.Helper()
	f := &fixturePricingClient{}
	for _, name := range recordedPriceLists {
		raw, err := os.ReadFile(filepath.Join("..", "pricing", "testdata", name))
		require.NoError(t, err)
		var products []map[string]any
		require.NoError(t, json.Unmarshal(raw, &products))
		f.products = append(f.products, products...)
	}
	return f
}

// TestRecordedStorage_BudgetGatePrices is the budget gate's storage pricing
// against the real Price List. With the API on (the default):
//
//   - DEEP_ARCHIVE was priced at $0.021 per GB-month, the staging charge
//     (TimedStorage-GDA-Staging), the only "Glacier Deep Archive" product in
//     AmazonS3's Storage family: 21x its storage price. It is priced from its
//     own service code, AmazonS3GlacierDeepArchive: $0.00099.
//   - GLACIER had no volume type, so it was always priced from the table. It is
//     "Amazon Glacier", $0.0036.
func TestRecordedStorage_BudgetGatePrices(t *testing.T) {
	tests := []struct {
		class  config.StorageClass
		want   float64
		source string
	}{
		{config.StorageClassStandard, 0.023, "aws_api"},
		{config.StorageClassStandardIA, 0.0125, "aws_api"},
		{config.StorageClassOneZoneIA, 0.01, "aws_api"},
		{config.StorageClassIntelligentTiering, 0.023, "aws_api"},
		{config.StorageClassGlacierIR, 0.004, "aws_api"},
		{config.StorageClassGlacier, 0.0036, "aws_api"},
		{config.StorageClassDeepArchive, 0.00099, "aws_api"},
	}
	for _, tt := range tests {
		t.Run(string(tt.class), func(t *testing.T) {
			pm := newTestPricingManager(t, newRecordedPricingClient(t))
			got, err := pm.getStoragePrice(context.Background(), tt.class, "us-east-1")
			require.NoError(t, err)
			assert.InDelta(t, tt.want, got, 1e-12, "%s storage per GB-month", tt.class)
			assert.Equal(t, tt.source, pm.storagePriceSource(tt.class, "us-east-1"), "%s source", tt.class)
		})
	}
}

// TestRecordedStorage_DeepArchiveGateEstimate: the budget gate's estimate for
// 1 TB of DEEP_ARCHIVE is at the Deep Archive storage price, not the staging
// rate.
func TestRecordedStorage_DeepArchiveGateEstimate(t *testing.T) {
	pm := newTestPricingManager(t, newRecordedPricingClient(t))
	est, err := pm.EstimateArchivalCost(context.Background(), 1024, 0, config.StorageClassDeepArchive, "us-east-1")
	require.NoError(t, err)
	// With each object's 40 KB overhead, 8 KB of it at STANDARD's price
	// (#1528).
	assert.InDelta(t, billedStorageCost(config.StorageClassDeepArchive, int(AssumedObjects(1024)), 1024), est.StorageCost, 1e-9)
	assert.Less(t, est.StorageCost, 1024*0.0011, "nowhere near the $0.021 staging rate")
}

// TestRecordedRequests_BudgetGatePrices is the gate's request pricing against
// the recorded API Request family and AmazonS3GlacierDeepArchive, per 1,000.
// DEEP_ARCHIVE's PUT is live: "PUT to Glacier Deep Archive" (operation
// PutObject), $0.05, not the group's $0.005 multipart-part rate. GLACIER's PUT
// is the Glacier service's Requests-Tier1, $0.03. Neither has a GET tier of its
// own: the table's.
func TestRecordedRequests_BudgetGatePrices(t *testing.T) {
	tests := []struct {
		verb   string
		class  config.StorageClass
		want   float64
		source string
	}{
		{"PUT", config.StorageClassStandard, 0.005, "aws_api"},
		{"PUT", config.StorageClassIntelligentTiering, 0.005, "aws_api"},
		{"PUT", config.StorageClassStandardIA, 0.01, "aws_api"},
		{"PUT", config.StorageClassOneZoneIA, 0.01, "aws_api"},
		{"PUT", config.StorageClassGlacierIR, 0.02, "aws_api"},
		{"PUT", config.StorageClassDeepArchive, 0.05, "aws_api"},
		{"PUT", config.StorageClassGlacier, 0.03, "aws_api"},
		{"GET", config.StorageClassGlacier, 0.0004, "fallback"},
		{"GET", config.StorageClassStandard, 0.0004, "aws_api"},
		{"GET", config.StorageClassStandardIA, 0.001, "aws_api"},
		{"GET", config.StorageClassGlacierIR, 0.01, "aws_api"},
		{"GET", config.StorageClassDeepArchive, 0.0004, "fallback"},
	}
	for _, tt := range tests {
		t.Run(tt.verb+"_"+string(tt.class), func(t *testing.T) {
			pm := newTestPricingManager(t, newRecordedPricingClient(t))
			got, err := pm.getRequestPrice(context.Background(), tt.verb, tt.class, "us-east-1")
			require.NoError(t, err)
			assert.InDelta(t, tt.want, got, 1e-12, "%s %s per 1,000", tt.verb, tt.class)
			assert.Equal(t, tt.source, pm.requestPriceSource(tt.verb, tt.class, "us-east-1"))
		})
	}
}

// TestRecordedEgress_Live: data transfer out to the internet is priced from
// AWSDataTransfer's first tier, $0.09 per GB. It was always the table's.
func TestRecordedEgress_Live(t *testing.T) {
	client := newRecordedPricingClient(t)
	pm := newTestPricingManager(t, client)
	got, err := pm.getDataTransferPrice(context.Background(), "download", "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, 0.09, got, 1e-12)
	assert.Equal(t, "aws_api", pm.cachedSource("transfer_download_us-east-1"))
	assert.True(t, client.queriedService("AWSDataTransfer", "fromRegionCode", "us-east-1"),
		"egress must be asked of AWSDataTransfer, from the region")

	up, err := pm.getDataTransferPrice(context.Background(), "upload", "us-east-1")
	require.NoError(t, err)
	assert.Zero(t, up, "data transfer in is free")
}
