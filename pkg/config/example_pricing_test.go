package config

import (
	"path/filepath"
	"reflect"
	"testing"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestPricingExample_EveryKeyIsRead keeps examples/cargoship-pricing.yaml,
// the CLI-ready contract-pricing example (#1416), in the shape the CLI reads:
// it parses, sets the keys it shows, and sets no key that nothing reads. Copied
// into ~/.cargoship.yaml, a key it set that the CLI ignores would be named on
// every run, and teach a setting that does nothing.
func TestPricingExample_EveryKeyIsRead(t *testing.T) {
	s, err := ReadFileSettings(filepath.Join("..", "..", "examples", "cargoship-pricing.yaml"))
	if err != nil {
		t.Fatalf("the example must parse: %v", err)
	}
	if len(s.Unread) != 0 || len(s.CostControl) != 0 {
		t.Errorf("the example sets keys the CLI doesn't read: %v %v", s.Unread, s.CostControl)
	}
	if s.BudgetStore != "s3://my-lab-bucket/cargoship-budgets" {
		t.Errorf("BudgetStore = %q", s.BudgetStore)
	}
	if s.RequireLivePricing {
		t.Error("the example sets require_live_pricing: false")
	}

	p := s.Pricing
	wantDiscounts := []awsconfig.Discount{
		{Name: "EDP", Percent: 8},
		{Name: "PPA archive", Percent: 15,
			StorageClasses: []awsconfig.StorageClass{awsconfig.StorageClassGlacier, awsconfig.StorageClassDeepArchive},
			Components:     []string{"storage", "retrieval"}},
	}
	if !reflect.DeepEqual(p.Discounts, wantDiscounts) {
		t.Errorf("Discounts = %+v\nwant        %+v", p.Discounts, wantDiscounts)
	}
	if rate, ok := p.PriceOverrides[awsconfig.StorageClassDeepArchive].Rate(awsconfig.OverrideStoragePerGBMonth); !ok || rate != 0.0008 {
		t.Errorf("DEEP_ARCHIVE storage override = %v, %v; want 0.0008", rate, ok)
	}
	if w := p.EgressWaiver; w == nil || w.Program != awsconfig.EgressWaiverGDEW || w.Percent == nil || *w.Percent != 100 {
		t.Errorf("EgressWaiver = %+v; want gdew at 100%%", w)
	}
}
