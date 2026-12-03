package pricing

import (
	"math"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestContractRetrieval (#1442): the restore requests and the per-GB fee, by
// class and tier, at list and net. The classes read without a restore bill no
// requests; STANDARD and INTELLIGENT_TIERING bill nothing.
func TestContractRetrieval(t *testing.T) {
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }
	for _, tt := range []struct {
		class           config.StorageClass
		tier            string
		requests, perGB float64 // 2,000 objects, 100 GB
	}{
		{config.StorageClassGlacier, "Expedited", 20, 3},
		{config.StorageClassGlacier, "Standard", 0.10, 1},
		{config.StorageClassGlacier, "Bulk", 0, 0},
		{config.StorageClassDeepArchive, "Standard", 0.20, 2},
		{config.StorageClassDeepArchive, "Expedited", 0.20, 2}, // no Expedited: priced as Standard
		{config.StorageClassDeepArchive, "Bulk", 0.05, 0.25},
		{config.StorageClassGlacierIR, "Expedited", 0, 3},
		{config.StorageClassStandardIA, "Standard", 0, 1},
		{config.StorageClassOneZoneIA, "Bulk", 0, 1},
		{config.StorageClassStandard, "Standard", 0, 0},
		{config.StorageClassIntelligentTiering, "Standard", 0, 0},
	} {
		got := (*Contract)(nil).Retrieval(tt.class, tt.tier, 2000, 100)
		if !near(got.Requests.ListCost, tt.requests) || !near(got.PerGB.ListCost, tt.perGB) {
			t.Errorf("%s %s: requests $%v, per GB $%v; want $%v, $%v", tt.class, tt.tier,
				got.Requests.ListCost, got.PerGB.ListCost, tt.requests, tt.perGB)
		}
		if !near(got.Total().NetCost, tt.requests+tt.perGB) || got.Total().Savings != 0 || got.Applied != nil {
			t.Errorf("%s %s: no contract, but got %+v", tt.class, tt.tier, got)
		}
	}

	override := 0.001
	c := NewContract(&config.PricingConfig{
		Discounts:      []config.Discount{{Name: "PPA retrieval", Percent: 50, Components: []string{config.PriceComponentRetrieval}}},
		PriceOverrides: map[config.StorageClass]config.PriceOverride{config.StorageClassGlacier: {RetrievalPerGB: &override}},
	})
	got := c.Retrieval(config.StorageClassGlacier, "Expedited", 2000, 100)
	if !near(got.PerGB.NetCost, 0.1) || !near(got.Requests.NetCost, 10) || !near(got.Total().ListCost, 23) {
		t.Errorf("GLACIER under the contract: %+v; want the override's $0.10 per GB and half of the $20 of requests", got)
	}
	want := []string{"cost_control.pricing.price_overrides.GLACIER.retrieval_per_gb", "PPA retrieval"}
	if len(got.Applied) != 2 || got.Applied[0] != want[0] || got.Applied[1] != want[1] {
		t.Errorf("applied %v, want %v", got.Applied, want)
	}
	if ir := c.Retrieval(config.StorageClassGlacierIR, "Standard", 0, 100); !near(ir.PerGB.NetCost, 1.5) {
		t.Errorf("GLACIER_IR under a retrieval discount: $%v, want half of $3", ir.PerGB.NetCost)
	}
}
