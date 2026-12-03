package cost

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// familyPricingClient answers storage queries and fails request queries (or
// the reverse), so one GetCurrentPricing call mixes API and fallback prices.
type familyPricingClient struct {
	failFamily string
}

func (f *familyPricingClient) GetProducts(_ context.Context, in *pricing.GetProductsInput, _ ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
	for _, flt := range in.Filters {
		if aws.ToString(flt.Field) == "productFamily" && aws.ToString(flt.Value) == f.failFamily {
			return nil, errors.New("AccessDeniedException: not authorized to perform pricing:GetProducts")
		}
	}
	return &pricing.GetProductsOutput{PriceList: []string{storageProduct("Standard", "0.0230000000")}}, nil
}

// TestGetCurrentPricing_SourceSaysWhereThePricesCameFrom pins #1300: `cost
// pricing --json` reported "source":"aws_pricing_api" whenever the API was
// enabled in config, even when every lookup had failed and the numbers were
// the static fallback table. "price_sources" says where each price came from.
func TestGetCurrentPricing_SourceSaysWhereThePricesCameFrom(t *testing.T) {
	denied := &fakePricingClient{err: errors.New("AccessDeniedException: not authorized to perform pricing:GetProducts")}
	answers := &fakePricingClient{products: []string{
		storageProduct("Standard", "0.0230000000"),
		requestProduct("S3-API-Tier1", "0.0000050000"),
		requestProduct("S3-API-Tier2", "0.0000004000"),
	}}
	tests := []struct {
		name   string
		useAPI bool
		client pricingAPIClient
		want   string
		// Spot checks of price_sources: storage class or request -> label.
		storage  map[string]string
		requests map[string]string
	}{
		{name: "API disabled", want: "fallback_pricing",
			storage: map[string]string{"STANDARD": "fallback_pricing"}, requests: map[string]string{"put_per_1000": "fallback_pricing"}},
		{name: "API enabled but every lookup fails", useAPI: true, client: denied, want: "fallback_pricing",
			storage: map[string]string{"STANDARD": "fallback_pricing"}, requests: map[string]string{"get_per_1000": "fallback_pricing"}},
		{name: "API enabled with no client", useAPI: true, want: "fallback_pricing"},
		// This fake answers every query with a STANDARD storage product and
		// STANDARD's request tiers, which price no other class: GLACIER's and
		// DEEP_ARCHIVE's storage queries get no product of their own, so they
		// are the table's, and the run is honestly "mixed".
		{name: "API answers every lookup it can", useAPI: true, client: answers, want: "mixed",
			storage:  map[string]string{"STANDARD": "aws_pricing_api", "DEEP_ARCHIVE": "fallback_pricing", "GLACIER": "fallback_pricing"},
			requests: map[string]string{"put_per_1000": "aws_pricing_api", "get_per_1000": "aws_pricing_api"}},
		{name: "API answers storage only", useAPI: true, client: &familyPricingClient{failFamily: "API Request"}, want: "mixed",
			storage: map[string]string{"STANDARD": "aws_pricing_api"}, requests: map[string]string{"put_per_1000": "fallback_pricing"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.CostControlConfig{Pricing: config.PricingConfig{
				UseAWSPricingAPI:     tt.useAPI,
				Currency:             "USD",
				PricingCacheDuration: "24h",
			}}
			m, err := NewManager(cfg, aws.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			require.NoError(t, err)
			m.pricingMgr.pricingAPI = tt.client

			got, err := m.GetCurrentPricing(context.Background(), "us-east-1")
			require.NoError(t, err)
			assert.Equal(t, tt.want, got["source"])
			sources, ok := got["price_sources"].(map[string]map[string]string)
			require.True(t, ok, "price_sources: %#v", got["price_sources"])
			for class, want := range tt.storage {
				assert.Equal(t, want, sources["storage_per_gb_month"][class], "storage %s", class)
			}
			for req, want := range tt.requests {
				assert.Equal(t, want, sources["requests"][req], "request %s", req)
			}
		})
	}
}

// TestGetCurrentPricing_NetOfTheContract: `cost pricing` lists AWS's prices,
// with their sources, and with contract pricing (#1391) each one's net price
// beside it: an override where one is set, else the list less the discounts.
func TestGetCurrentPricing_NetOfTheContract(t *testing.T) {
	glacier := 0.003
	cfg := &config.CostControlConfig{Pricing: config.PricingConfig{
		Currency:             "USD",
		PricingCacheDuration: "24h",
		Discounts:            []config.Discount{{Name: "EDP", Percent: 10}},
		PriceOverrides:       map[config.StorageClass]config.PriceOverride{config.StorageClassGlacier: {StoragePerGBMonth: &glacier}},
	}}
	m, err := NewManager(cfg, aws.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)

	got, err := m.GetCurrentPricing(context.Background(), "us-east-1")
	require.NoError(t, err)
	assert.Equal(t, "fallback_pricing", got["source"], "the list prices are the table's")
	list := got["storage_per_gb_month"].(map[string]float64)
	net := got["storage_per_gb_month_net"].(map[string]float64)
	assert.Equal(t, 0.003, net["GLACIER"])
	assert.InDelta(t, 0.9*list["STANDARD"], net["STANDARD"], 1e-15)
	reqNet := got["requests_net"].(map[string]float64)
	assert.InDelta(t, 0.9*got["requests"].(map[string]float64)["put_per_1000"], reqNet["put_per_1000"], 1e-15)
	assert.Equal(t, []string{"EDP", "cost_control.pricing.price_overrides.GLACIER.storage_per_gb_month"}, got["discounts_applied"])

	// No contract: no net figures.
	m, err = NewManager(&config.CostControlConfig{Pricing: config.PricingConfig{Currency: "USD", PricingCacheDuration: "24h"}},
		aws.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	got, err = m.GetCurrentPricing(context.Background(), "us-east-1")
	require.NoError(t, err)
	assert.NotContains(t, got, "storage_per_gb_month_net")
}
