package s3

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3sdk "github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// TestCheck_RetrievalNetOfTheContract: the retrieval estimate restore and
// browse check --max-restore-cost against is net of the contract pricing
// (#1391): a retrieval_per_gb override replaces GLACIER's per-GB price, and a
// retrieval discount comes off DEEP_ARCHIVE's.
func TestCheck_RetrievalNetOfTheContract(t *testing.T) {
	gib := aws.Int64(1024 * 1024 * 1024)
	client := &mockGlacierClient{heads: map[string]*s3sdk.HeadObjectOutput{
		"cold.tar.zst": {StorageClass: s3types.StorageClassGlacier, ContentLength: gib},
		"deep.tar.zst": {StorageClass: s3types.StorageClassDeepArchive, ContentLength: gib},
	}}
	override := 0.004
	gr := NewGlacierRestorer(client, 0)
	gr.Contract = pricing.NewContract(&config.PricingConfig{
		Discounts:      []config.Discount{{Name: "PPA retrieval", Percent: 50, Components: []string{config.PriceComponentRetrieval}}},
		PriceOverrides: map[config.StorageClass]config.PriceOverride{config.StorageClassGlacier: {RetrievalPerGB: &override}},
	})
	report, err := gr.Check(context.Background(), "b", []string{"cold.tar.zst", "deep.tar.zst"}, RestoreTierStandard)
	require.NoError(t, err)
	// List: $0.01 (GLACIER standard) + $0.02 (DEEP_ARCHIVE standard), and a
	// restore request each, $0.00005 + $0.0001 (#1442). Net: the override's
	// $0.004 + half of $0.02, and half of each request: the override is per
	// GB, and doesn't replace the request's price.
	assert.InDelta(t, 0.03015, report.RetrievalListNet.ListCost, 1e-12)
	assert.InDelta(t, 0.014075, report.EstimatedCostUSD, 1e-12)
	assert.Equal(t, report.EstimatedCostUSD, report.RetrievalListNet.NetCost)
	assert.InDelta(t, 0.016075, report.RetrievalListNet.Savings, 1e-12)
	assert.InDelta(t, 0.000075, report.RestoreRequestsListNet.NetCost, 1e-12)
	assert.Equal(t, 2, report.RestoreRequests)
	assert.Equal(t, []string{"cost_control.pricing.price_overrides.GLACIER.retrieval_per_gb", "PPA retrieval"}, report.DiscountsApplied)
	assert.Contains(t, FormatAccessibilityReport(report, RestoreTierStandard),
		"💰 Estimated retrieval cost: $0.0141 USD net (list $0.0301, savings $0.0161) (2.00 GB at Standard tier)\n"+
			"   including $0.0001 for 2 restore request(s)\n")

	// Without a contract: list, as before.
	plain, err := NewGlacierRestorer(client, 0).Check(context.Background(), "b", []string{"cold.tar.zst", "deep.tar.zst"}, RestoreTierStandard)
	require.NoError(t, err)
	assert.InDelta(t, 0.03015, plain.EstimatedCostUSD, 1e-12)
	assert.Zero(t, plain.RetrievalListNet.Savings)
	assert.Contains(t, FormatAccessibilityReport(plain, RestoreTierStandard), "💰 Estimated retrieval cost: $0.0301 USD (2.00 GB at Standard tier)")
}
