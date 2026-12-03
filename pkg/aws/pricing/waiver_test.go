package pricing

import (
	"math"
	"reflect"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestContract_EgressWaiver: a GDEW waiver takes its percent off internet
// egress, last, after any egress discount; it touches no other price (#1391).
func TestContract_EgressWaiver(t *testing.T) {
	pct := func(v float64) *float64 { return &v }
	for _, tt := range []struct {
		name    string
		waiver  *config.EgressWaiver
		net     float64
		applied []string
		waived  float64
	}{
		{"default is 100%", &config.EgressWaiver{Program: config.EgressWaiverGDEW}, 0, []string{"EDP", GDEWName}, 100},
		{"60% passed on", &config.EgressWaiver{Program: config.EgressWaiverGDEW, Percent: pct(60)}, 0.09 * 0.9 * 0.4, []string{"EDP", GDEWName}, 60},
		{"0% waives nothing", &config.EgressWaiver{Program: config.EgressWaiverGDEW, Percent: pct(0)}, 0.09 * 0.9, []string{"EDP"}, 0},
		{"program none", &config.EgressWaiver{Program: config.EgressWaiverNone}, 0.09 * 0.9, []string{"EDP"}, 0},
		{"no waiver", nil, 0.09 * 0.9, []string{"EDP"}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := NewContract(&config.PricingConfig{Discounts: []config.Discount{{Name: "EDP", Percent: 10}}, EgressWaiver: tt.waiver})
			r := c.Rate("", pricingfallback.ComponentEgress, "", 0.09)
			if math.Abs(r.Net-tt.net) > 1e-15 || r.List != 0.09 || r.Waived != tt.waived || !reflect.DeepEqual(r.Applied, tt.applied) {
				t.Errorf("Rate = %+v, want net %v waived %v applied %v", r, tt.net, tt.waived, tt.applied)
			}
			if got := c.EgressWaiverPercent(); got != tt.waived {
				t.Errorf("EgressWaiverPercent = %v, want %v", got, tt.waived)
			}
			// Nothing but egress.
			s := c.Rate(config.StorageClassGlacier, pricingfallback.ComponentRetrieval, "", 0.01)
			if math.Abs(s.Net-0.009) > 1e-15 || s.Waived != 0 {
				t.Errorf("retrieval %+v: the waiver is egress only", s)
			}
		})
	}
	if NewContract(&config.PricingConfig{EgressWaiver: &config.EgressWaiver{Program: config.EgressWaiverGDEW}}).Empty() {
		t.Error("a contract with only a waiver is not empty")
	}
	var nilContract *Contract
	if nilContract.EgressWaiverPercent() != 0 {
		t.Error("a nil contract waives")
	}
	if GDEWLabel != "waived under GDEW (applied at the payer account; credit expected next month)" {
		t.Errorf("GDEWLabel = %q", GDEWLabel)
	}
}
