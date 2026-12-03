package config

import (
	"math"
	"strings"
	"testing"
)

func price(v float64) *float64 { return &v }

// TestPricingConfig_Validate pins what contract pricing refuses (#1391): a
// discount outside [0, 100), one without a name or with another's, an unknown
// class or component, egress limited to storage classes, and an override for an
// unknown class or with a negative rate.
func TestPricingConfig_Validate(t *testing.T) {
	ok := []PricingConfig{
		{},
		{Discounts: []Discount{{Name: "EDP", Percent: 0}, {Name: "PPA", Percent: 99.9, StorageClasses: []StorageClass{StorageClassGlacier},
			Components: []string{PriceComponentStorage, PriceComponentRetrieval}}}},
		{Discounts: []Discount{{Name: "egress", Percent: 15, Components: []string{PriceComponentEgress}}}},
		{PriceOverrides: map[StorageClass]PriceOverride{StorageClassDeepArchive: {StoragePerGBMonth: price(0), PutPer1000: price(0.04)}}},
	}
	for i, p := range ok {
		if err := p.Validate(); err != nil {
			t.Errorf("ok[%d]: %v", i, err)
		}
	}

	bad := []struct {
		name string
		p    PricingConfig
		want string
	}{
		{"100 percent", PricingConfig{Discounts: []Discount{{Name: "EDP", Percent: 100}}}, "cost_control.pricing.discounts[0] (EDP): percent must be at least 0 and below 100, not 100"},
		{"negative", PricingConfig{Discounts: []Discount{{Name: "EDP", Percent: -1}}}, "not -1"},
		{"NaN", PricingConfig{Discounts: []Discount{{Name: "EDP", Percent: math.NaN()}}}, "not NaN"},
		{"no name", PricingConfig{Discounts: []Discount{{Name: " ", Percent: 5}}}, "cost_control.pricing.discounts[0] needs a name"},
		{"same name", PricingConfig{Discounts: []Discount{{Name: "EDP", Percent: 5}, {Name: "EDP", Percent: 6}}}, `discounts[1]: two discounts are named "EDP"`},
		{"unknown class", PricingConfig{Discounts: []Discount{{Name: "x", Percent: 5, StorageClasses: []StorageClass{"COLD"}}}}, `unknown storage class "COLD"`},
		{"unknown component", PricingConfig{Discounts: []Discount{{Name: "x", Percent: 5, Components: []string{"transfer"}}}}, `unknown component "transfer" (one of: storage, requests, retrieval, egress, monitoring)`},
		{"egress by class", PricingConfig{Discounts: []Discount{{Name: "x", Percent: 5, StorageClasses: []StorageClass{StorageClassGlacier},
			Components: []string{PriceComponentEgress}}}}, "egress has no storage class"},
		{"override class", PricingConfig{PriceOverrides: map[StorageClass]PriceOverride{"COLD": {StoragePerGBMonth: price(1)}}}, `cost_control.pricing.price_overrides.COLD: unknown storage class "COLD"`},
		{"negative override", PricingConfig{PriceOverrides: map[StorageClass]PriceOverride{StorageClassGlacier: {GetPer1000: price(-0.1)}}},
			"cost_control.pricing.price_overrides.GLACIER.get_per_1000 must be a price of 0 or more, not -0.1"},
		{"infinite override", PricingConfig{PriceOverrides: map[StorageClass]PriceOverride{StorageClassGlacier: {GetPer1000: price(math.Inf(1))}}}, "not +Inf"},
	}
	for _, tt := range bad {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.p.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Validate() = %v, want an error containing %q", err, tt.want)
			}
		})
	}
}

func TestPriceOverride_Rates(t *testing.T) {
	var o PriceOverride
	for i, k := range PriceOverrideKeys() {
		if _, set := o.Rate(k); set {
			t.Fatalf("%s set on the zero override", k)
		}
		if !o.SetRate(k, float64(i)) {
			t.Fatalf("SetRate(%s) refused", k)
		}
		if r, set := o.Rate(k); !set || r != float64(i) {
			t.Fatalf("Rate(%s) = %v, %v", k, r, set)
		}
	}
	if o.SetRate("storage_per_gb", 1) {
		t.Error("SetRate took an unknown key")
	}
	if _, set := o.Rate("storage_per_gb"); set {
		t.Error("Rate of an unknown key is set")
	}
}

func TestDiscount_AppliesTo(t *testing.T) {
	d := Discount{Name: "x", Percent: 5, StorageClasses: []StorageClass{StorageClassGlacier}, Components: []string{PriceComponentStorage}}
	if !d.AppliesTo(StorageClassGlacier, PriceComponentStorage) {
		t.Error("misses its own class and component")
	}
	if d.AppliesTo(StorageClassStandard, PriceComponentStorage) || d.AppliesTo(StorageClassGlacier, PriceComponentRequests) || d.AppliesTo("", PriceComponentStorage) {
		t.Error("applies beyond its class and component")
	}
	all := Discount{Name: "EDP", Percent: 5}
	for _, c := range PriceComponents() {
		if !all.AppliesTo("", c) || !all.AppliesTo(StorageClassDeepArchive, c) {
			t.Errorf("an unlimited discount misses %s", c)
		}
	}
}

func TestPricingConfig_HasContract(t *testing.T) {
	if (PricingConfig{}).HasContract() || DefaultAWSConfig().CostControl.Pricing.HasContract() {
		t.Error("no contract by default")
	}
	if !(PricingConfig{Discounts: []Discount{{Name: "EDP", Percent: 1}}}).HasContract() {
		t.Error("a discount is a contract")
	}
	if !(PricingConfig{PriceOverrides: map[StorageClass]PriceOverride{StorageClassGlacier: {}}}).HasContract() {
		t.Error("an override is a contract")
	}
}
