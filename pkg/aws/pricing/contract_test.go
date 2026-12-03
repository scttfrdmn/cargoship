package pricing

import (
	"math"
	"reflect"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

func rate(v float64) *float64 { return &v }

// TestContract_Rate pins the contract-pricing rules (#1391): discounts compound
// in the order listed and apply only where they name; an override replaces the
// list price and no discount stacks on it.
func TestContract_Rate(t *testing.T) {
	cfg := &config.PricingConfig{
		Discounts: []config.Discount{
			{Name: "EDP", Percent: 10},
			{Name: "PPA archive", Percent: 20, StorageClasses: []config.StorageClass{config.StorageClassGlacier, config.StorageClassDeepArchive}},
			{Name: "egress PPA", Percent: 50, Components: []string{config.PriceComponentEgress}},
			{Name: "zero", Percent: 0},
		},
		PriceOverrides: map[config.StorageClass]config.PriceOverride{
			config.StorageClassDeepArchive: {StoragePerGBMonth: rate(0.0008), GetPer1000: rate(0)},
			config.StorageClassGlacier:     {RetrievalPerGB: rate(0.005)},
		},
	}
	c := NewContract(cfg)
	tests := []struct {
		name      string
		class     config.StorageClass
		component pricingfallback.Component
		verb      string
		list      float64
		net       float64
		applied   []string
		override  bool
	}{
		{"EDP only", config.StorageClassStandard, pricingfallback.ComponentStorage, "", 0.023, 0.023 * 0.9, []string{"EDP"}, false},
		{"EDP then PPA compound", config.StorageClassGlacier, pricingfallback.ComponentStorage, "", 0.0036, 0.0036 * 0.9 * 0.8, []string{"EDP", "PPA archive"}, false},
		{"PPA on requests too", config.StorageClassGlacier, pricingfallback.ComponentRequests, "PUT", 0.03, 0.03 * 0.9 * 0.8, []string{"EDP", "PPA archive"}, false},
		{"override replaces, no discount on top", config.StorageClassDeepArchive, pricingfallback.ComponentStorage, "", 0.00099, 0.0008,
			[]string{"cost_control.pricing.price_overrides.DEEP_ARCHIVE.storage_per_gb_month"}, true},
		{"override of 0", config.StorageClassDeepArchive, pricingfallback.ComponentRequests, "GET", 0.0004, 0,
			[]string{"cost_control.pricing.price_overrides.DEEP_ARCHIVE.get_per_1000"}, true},
		{"a PUT isn't the GET override", config.StorageClassDeepArchive, pricingfallback.ComponentRequests, "PUT", 0.05, 0.05 * 0.9 * 0.8, []string{"EDP", "PPA archive"}, false},
		{"DELETE has no override", config.StorageClassDeepArchive, pricingfallback.ComponentRequests, "DELETE", 0, 0, []string{"EDP", "PPA archive"}, false},
		{"retrieval per GB overridden", config.StorageClassGlacier, pricingfallback.ComponentRetrieval, "", 0.01, 0.005,
			[]string{"cost_control.pricing.price_overrides.GLACIER.retrieval_per_gb"}, true},
		{"a restore request isn't per GB", config.StorageClassGlacier, pricingfallback.ComponentRetrieval, VerbRestoreRequest, 0.05, 0.05 * 0.9 * 0.8, []string{"EDP", "PPA archive"}, false},
		{"egress: no class, so no class-limited discount", "", pricingfallback.ComponentEgress, "", 0.09, 0.09 * 0.9 * 0.5, []string{"EDP", "egress PPA"}, false},
		{"egress PPA is egress only", config.StorageClassStandard, pricingfallback.ComponentMonitoring, "", 0.0025, 0.0025 * 0.9, []string{"EDP"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := c.Rate(tt.class, tt.component, tt.verb, tt.list)
			if r.List != tt.list || math.Abs(r.Net-tt.net) > 1e-15 || r.Override != tt.override || !reflect.DeepEqual(r.Applied, tt.applied) {
				t.Errorf("Rate = %+v, want list %v net %v applied %v override %v", r, tt.list, tt.net, tt.applied, tt.override)
			}
		})
	}
}

// TestContract_None: no contract, or an empty one, changes no price.
func TestContract_None(t *testing.T) {
	for _, c := range []*Contract{nil, NewContract(nil), NewContract(&config.PricingConfig{})} {
		if !c.Empty() {
			t.Fatalf("%+v is not empty", c)
		}
		r := c.Rate(config.StorageClassStandard, pricingfallback.ComponentStorage, "", 0.023)
		if r.Net != 0.023 || r.List != 0.023 || len(r.Applied) != 0 || r.Override {
			t.Errorf("Rate = %+v, want the list price unchanged", r)
		}
	}
}

// TestContract_CopiesItsDiscounts: a contract keeps its own discounts, so a
// config changed after it was made doesn't change its prices.
func TestContract_CopiesItsDiscounts(t *testing.T) {
	cfg := &config.PricingConfig{Discounts: []config.Discount{{Name: "EDP", Percent: 10}}}
	c := NewContract(cfg)
	cfg.Discounts[0].Percent = 50
	if r := c.Rate(config.StorageClassStandard, pricingfallback.ComponentStorage, "", 1); math.Abs(r.Net-0.9) > 1e-15 {
		t.Errorf("Net = %v, want 0.9", r.Net)
	}
}

func TestAmount(t *testing.T) {
	a := NewAmount(10, 8)
	if a.Savings != 2 {
		t.Fatalf("Savings = %v", a.Savings)
	}
	if got := a.Plus(NewAmount(5, 5)); got != NewAmount(15, 13) {
		t.Errorf("Plus = %+v", got)
	}
	if got := a.Times(0.5); got != NewAmount(5, 4) {
		t.Errorf("Times = %+v", got)
	}
	if got := (Rate{List: 0.5, Net: 0.25}).Cost(4); got != NewAmount(2, 1) {
		t.Errorf("Cost = %+v", got)
	}
}

func TestMergeNames(t *testing.T) {
	got := MergeNames([]string{"EDP"}, "PPA", "EDP", "GDEW", "PPA")
	if want := []string{"EDP", "PPA", "GDEW"}; !reflect.DeepEqual(got, want) {
		t.Errorf("MergeNames = %v, want %v", got, want)
	}
}

// TestPriceComponents_AreTheFallbackComponents: the components a discount can
// name are the ones every price is recorded under.
func TestPriceComponents_AreTheFallbackComponents(t *testing.T) {
	var want []string
	for _, c := range pricingfallback.Components() {
		want = append(want, string(c))
	}
	if got := config.PriceComponents(); !reflect.DeepEqual(got, want) {
		t.Errorf("config.PriceComponents() = %v, pricingfallback.Components() = %v", got, want)
	}
}
