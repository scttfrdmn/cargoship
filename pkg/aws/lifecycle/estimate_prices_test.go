package lifecycle

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestEstimateSavings_TablePrices pins #1443: `lifecycle --estimate-size`
// priced from a table of its own, with GLACIER at $0.004 (the recorded Price
// List has $0.0036), INTELLIGENT_TIERING at $0.0225 ($0.023), and GLACIER_IR
// falling through to STANDARD's $0.023 ($0.004). It is the one table's now
// (#237).
func TestEstimateSavings_TablePrices(t *testing.T) {
	m := NewManager(&MockS3Client{}, "test-bucket")
	const sizeGB = 1000.0
	for _, final := range []config.StorageClass{config.StorageClassGlacier, config.StorageClassGlacierIR,
		config.StorageClassIntelligentTiering, config.StorageClassStandardIA, config.StorageClassDeepArchive} {
		t.Run(string(final), func(t *testing.T) {
			tmpl := PolicyTemplate{ID: "t", Name: "t", Rules: []LifecycleRule{{ID: "r", Status: "Enabled",
				Transitions: []Transition{{Days: 30, StorageClass: string(final)}}}}}
			est, err := m.EstimateSavings(context.Background(), tmpl, sizeGB)
			require.NoError(t, err)
			assert.InDelta(t, sizeGB*pricingfallback.StoragePrice(config.StorageClassStandard), est.CurrentMonthlyCost, 1e-9)
			assert.InDelta(t, sizeGB*pricingfallback.StoragePrice(final), est.OptimizedMonthlyCost, 1e-9,
				"%s is priced from the one table", final)
		})
	}
}

// TestEstimateSavings_PricerNetOfTheContract: with a pricer (the CLI's
// costs.Calculator), each price is its net one.
func TestEstimateSavings_PricerNetOfTheContract(t *testing.T) {
	contract := pricing.NewContract(&config.PricingConfig{Discounts: []config.Discount{{Name: "EDP", Percent: 10}}})
	m := NewManager(&MockS3Client{}, "test-bucket").WithPricer(contractPricer{contract})
	tmpl := PolicyTemplate{ID: "t", Rules: []LifecycleRule{{ID: "r", Status: "Enabled",
		Transitions: []Transition{{Days: 90, StorageClass: "GLACIER"}}}}}
	est, err := m.EstimateSavings(context.Background(), tmpl, 1000)
	require.NoError(t, err)
	assert.InDelta(t, 0.9*1000*pricingfallback.StoragePrice(config.StorageClassStandard), est.CurrentMonthlyCost, 1e-9)
	assert.InDelta(t, 0.9*1000*pricingfallback.StoragePrice(config.StorageClassGlacier), est.OptimizedMonthlyCost, 1e-9)
	assert.InDelta(t, 100*(1-pricingfallback.StoragePrice(config.StorageClassGlacier)/pricingfallback.StoragePrice(config.StorageClassStandard)),
		est.SavingsPercent, 1e-9)

	// #1446: list and net, so the CLI can show both.
	assert.Equal(t, "GLACIER", est.FinalStorageClass)
	assert.InDelta(t, 1000*pricingfallback.StoragePrice(config.StorageClassStandard), est.CurrentMonthly.ListCost, 1e-9)
	assert.InDelta(t, est.CurrentMonthlyCost, est.CurrentMonthly.NetCost, 1e-12)
	assert.InDelta(t, 1000*pricingfallback.StoragePrice(config.StorageClassGlacier), est.OptimizedMonthly.ListCost, 1e-9)
	assert.InDelta(t, est.OptimizedMonthlyCost, est.OptimizedMonthly.NetCost, 1e-12)
	assert.InDelta(t, 0.1*est.CurrentMonthly.ListCost, est.CurrentMonthly.Savings, 1e-9)
}

// contractPricer prices from the table, net of c.
type contractPricer struct{ c *pricing.Contract }

func (p contractPricer) StorageRate(_ context.Context, class config.StorageClass) pricing.Rate {
	return p.c.Rate(class, pricingfallback.ComponentStorage, "", pricingfallback.StoragePrice(class))
}
