package cost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// #1391 PR 4: internet egress, priced live from AWSDataTransfer
// (getDataTransferPrice("download")), net of the contract pricing and of a
// GDEW waiver.

func egressManager(t *testing.T, pricing config.PricingConfig, client pricelist.PricingClient) *PricingManager {
	t.Helper()
	pricing.UseAWSPricingAPI, pricing.Currency, pricing.PricingCacheDuration = true, "USD", "24h"
	pm, err := NewPricingManager(&pricing, aws.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	return pm.WithPricingClient(client)
}

// TestEstimateEgressCost_GDEW: 100 GB out at the recorded $0.09 is $9 at list;
// under GDEW, $0 net and $9 saved, labelled as AWS applies it.
func TestEstimateEgressCost_GDEW(t *testing.T) {
	pm := egressManager(t, config.PricingConfig{EgressWaiver: &config.EgressWaiver{Program: config.EgressWaiverGDEW}}, newRecordedPricingClient(t))
	e, err := pm.EstimateEgressCost(context.Background(), 100, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, 0.09, e.ListPricePerGB, 1e-12)
	assert.Equal(t, pricelist.NewAmount(9, 0), roundAmount(e.Amount))
	assert.Equal(t, "aws_pricing_api", e.PriceSource)
	assert.Equal(t, 100.0, e.WaiverPercent)
	assert.Equal(t, "waived under GDEW (applied at the payer account; credit expected next month)", e.Waiver)
	assert.Equal(t, []string{pricelist.GDEWName}, e.DiscountsApplied)
	assert.Equal(t, EgressAssumption, e.Assumes)

	doc, err := json.Marshal(e)
	require.NoError(t, err)
	for _, want := range []string{`"list_cost":9`, `"net_cost":0`, `"savings":9`, `"waiver_percent":100`, `"price_source":"aws_pricing_api"`} {
		assert.Contains(t, string(doc), want)
	}
}

// TestEstimateEgressCost_Partial: a lower percent, after an egress discount.
func TestEstimateEgressCost_Partial(t *testing.T) {
	sixty := 60.0
	pm := egressManager(t, config.PricingConfig{
		Discounts:    []config.Discount{{Name: "egress PPA", Percent: 10, Components: []string{config.PriceComponentEgress}}},
		EgressWaiver: &config.EgressWaiver{Program: config.EgressWaiverGDEW, Percent: &sixty},
	}, newRecordedPricingClient(t))
	e, err := pm.EstimateEgressCost(context.Background(), 100, "us-east-1")
	require.NoError(t, err)
	assert.InDelta(t, 9, e.ListCost, 1e-9)
	assert.InDelta(t, 9*0.9*0.4, e.NetCost, 1e-9)
	assert.InDelta(t, e.ListCost-e.NetCost, e.Savings, 1e-12)
	assert.Equal(t, []string{"egress PPA", pricelist.GDEWName}, e.DiscountsApplied)
	assert.Equal(t, 60.0, e.WaiverPercent)
}

// TestEstimateEgressCost_NoWaiver: list = net, nothing named, no label.
func TestEstimateEgressCost_NoWaiver(t *testing.T) {
	pm := egressManager(t, config.PricingConfig{}, newRecordedPricingClient(t))
	e, err := pm.EstimateEgressCost(context.Background(), 10, "us-east-1")
	require.NoError(t, err)
	assert.Equal(t, pricelist.NewAmount(0.9, 0.9), roundAmount(e.Amount))
	assert.Empty(t, e.Waiver)
	assert.Zero(t, e.WaiverPercent)
	assert.Nil(t, e.DiscountsApplied)
}

// TestEstimateEgressCost_FallsBackLoudly: without live prices, egress is the
// table's $0.09 and says so on stderr.
func TestEstimateEgressCost_FallsBackLoudly(t *testing.T) {
	var stderr bytes.Buffer
	restore := pricingfallback.SetWarningOutput(&stderr)
	defer restore()
	pm := egressManager(t, config.PricingConfig{EgressWaiver: &config.EgressWaiver{Program: config.EgressWaiverGDEW}},
		&fakePricingClient{err: errors.New("AccessDeniedException: not authorized to perform pricing:GetProducts")})
	e, err := pm.EstimateEgressCost(context.Background(), 1, "us-east-1")
	require.NoError(t, err)
	assert.Equal(t, pricingfallback.InternetEgressUSDPerGB, e.ListPricePerGB)
	assert.Equal(t, "fallback_pricing", e.PriceSource)
	assert.Zero(t, e.NetCost)
	assert.Contains(t, stderr.String(), "⚠️  pricing: internet egress priced from CargoShip's built-in table")
	assert.Contains(t, stderr.String(), "AccessDeniedException")
}

// roundAmount rounds a to 1e-9, for exact comparison.
func roundAmount(a pricelist.Amount) pricelist.Amount {
	r := func(x float64) float64 { return float64(int64(x*1e9+0.5)) / 1e9 }
	return pricelist.NewAmount(r(a.ListCost), r(a.NetCost))
}
