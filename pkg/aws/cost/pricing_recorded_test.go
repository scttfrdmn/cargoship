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
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// newRecordedPricingClient serves the real us-east-1 Storage family recorded on
// 2026-12-03 (pkg/aws/pricing/testdata, #1277, #1391), applying each
// TERM_MATCH filter as GetProducts does.
func newRecordedPricingClient(t *testing.T) *fixturePricingClient {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "pricing", "testdata", "pricelist-s3-storage-us-east-1.recorded.json"))
	require.NoError(t, err)
	var products []map[string]any
	require.NoError(t, json.Unmarshal(raw, &products))
	return &fixturePricingClient{products: products}
}

// TestRecordedStorage_BudgetGatePrices is the budget gate's storage pricing
// against the real Price List. With the API on (the default):
//
//   - DEEP_ARCHIVE was priced at $0.021 per GB-month, the staging charge
//     (TimedStorage-GDA-Staging), the only "Glacier Deep Archive" product in the
//     Storage family: 21x its storage price. It has no live price now, and is
//     priced from the table.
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
		{config.StorageClassDeepArchive, 0.00099, "fallback"},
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
	assert.InDelta(t, 1024*pricingfallback.StoragePrice(config.StorageClassDeepArchive), est.StorageCost, 1e-9)
}
