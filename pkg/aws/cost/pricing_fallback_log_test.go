package cost

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// The fallback warnings of the tests that don't look at them go nowhere, so a
// test run's output isn't full of them.
func init() { pricingfallback.SetWarningOutput(io.Discard) }

// captureFallbackWarnings points pricingfallback.Warn at a buffer for the rest
// of t.
func captureFallbackWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	t.Cleanup(pricingfallback.SetWarningOutput(&buf))
	return &buf
}

// TestFallback_WarnsOncePerClassNotPerLookup is #1391 with the #657 guard:
// every price taken from the table says so on stderr, with the class, the
// reason and the table's age, once per run per class, component and reason
// (#1445), not on every lookup. Falling back is designed, non-fatal behaviour
// (a write-only fleet agent has no pricing:GetProducts by design), so a
// warning on every lookup made a healthy unattended backup look broken.
func TestFallback_WarnsOncePerClassNotPerLookup(t *testing.T) {
	buf := captureFallbackWarnings(t)
	denied := &fakePricingClient{err: &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform: pricing:GetProducts"}}
	for i := 0; i < 5; i++ {
		pm := newTestPricingManager(t, denied) // a manager per upload, as the gate makes
		pm.warn = pricingfallback.Warn
		_, err := pm.EstimateArchivalCost(context.Background(), 10, 0, config.StorageClassDeepArchive, "us-east-1")
		require.NoError(t, err)
	}
	out := buf.String()
	// #1528: DEEP_ARCHIVE's 8 KB an object of overhead is STANDARD storage.
	assert.Equal(t, 3, strings.Count(out, "\n"),
		"one warning each for DEEP_ARCHIVE's storage, its requests (PUTs and multipart parts) and its overhead's STANDARD storage, not one per lookup:\n%s", out)
	assert.Contains(t, out, "DEEP_ARCHIVE storage priced from CargoShip's built-in table (verified "+pricingfallback.VerifiedOn)
	assert.Contains(t, out, "STANDARD storage priced from CargoShip's built-in table (verified "+pricingfallback.VerifiedOn)
	assert.Contains(t, out, "DEEP_ARCHIVE requests priced from CargoShip's built-in table (verified "+pricingfallback.VerifiedOn)
	assert.Contains(t, out, "days old)")
	assert.Contains(t, out, "pricing:GetProducts isn't allowed")
}

// TestFallback_ReasonOnEachWarning: each reason says why the price is the
// table's.
func TestFallback_ReasonOnEachWarning(t *testing.T) {
	tests := []struct {
		name   string
		client pricingAPIClient
		class  config.StorageClass
		want   string
	}{
		{"no permission", &fakePricingClient{err: &smithy.GenericAPIError{Code: "AccessDeniedException"}}, config.StorageClassStandard,
			"refused the request (pricing:GetProducts isn't allowed)"},
		{"unreachable", &fakePricingClient{err: errors.New("dial tcp: no route to host")}, config.StorageClassStandard,
			"couldn't be reached (pricing GetProducts: dial tcp: no route to host)"},
		{"unsupported region", &fakePricingClient{}, config.StorageClassStandard,
			"has no S3 prices for us-east-1"},
		{"API off", nil, config.StorageClassStandard,
			"this command doesn't read live prices"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := captureFallbackWarnings(t)
			pm := newTestPricingManager(t, tt.client)
			pm.warn = pricingfallback.Warn
			if tt.client == nil {
				pm.pricingAPI = nil
			}
			_, err := pm.getStoragePrice(context.Background(), tt.class, "us-east-1")
			require.NoError(t, err)
			assert.Contains(t, buf.String(), tt.want)
		})
	}
}

// TestEstimate_FallbacksAreRecorded: the budget gate's estimate carries each
// price's source and, for the table's, why, so require_live_pricing can refuse
// it; and the table's verified_on date for the JSON.
func TestEstimate_FallbacksAreRecorded(t *testing.T) {
	pm := newTestPricingManager(t, newRecordedPricingClient(t))
	est, err := pm.EstimateArchivalCost(context.Background(), 10, 0, config.StorageClassIntelligentTiering, "us-east-1")
	require.NoError(t, err)
	assert.Equal(t, pricingfallback.SourceLive, est.PriceSources[pricingfallback.ComponentStorage]["INTELLIGENT_TIERING"])
	assert.Equal(t, pricingfallback.SourceLive, est.PriceSources[pricingfallback.ComponentRequests]["INTELLIGENT_TIERING PUT"])
	// 10 GB in about 102 objects of 100 MB: the monitoring fee, which is the table's.
	assert.Equal(t, pricingfallback.SourceTable, est.PriceSources[pricingfallback.ComponentMonitoring]["INTELLIGENT_TIERING"])
	require.Len(t, est.Fallbacks, 1)
	assert.Equal(t, pricingfallback.ReasonNotRead, est.Fallbacks[0].Reason)
	assert.Equal(t, pricingfallback.VerifiedOn, est.FallbackVerifiedOn)

	all, err := pm.EstimateArchivalCost(context.Background(), 10, 0, config.StorageClassDeepArchive, "us-east-1")
	require.NoError(t, err)
	assert.Empty(t, all.Fallbacks, "DEEP_ARCHIVE's storage and PUT are live (#1394)")
	assert.Empty(t, all.FallbackVerifiedOn)
}
