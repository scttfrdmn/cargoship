package config

import (
	"math"
	"strings"
	"testing"
)

// TestEgressWaiver: the program is gdew or none, the percent 0 to 100 and 100
// by default (#1391).
func TestEgressWaiver(t *testing.T) {
	var none *EgressWaiver
	if none.Active() || none.WaivedPercent() != 0 {
		t.Error("nil waives")
	}
	g := &EgressWaiver{Program: EgressWaiverGDEW}
	if !g.Active() || g.WaivedPercent() != 100 {
		t.Errorf("gdew: %v %v", g.Active(), g.WaivedPercent())
	}
	if w := (&EgressWaiver{Program: EgressWaiverGDEW, Percent: price(40)}); w.WaivedPercent() != 40 {
		t.Errorf("40%%: %v", w.WaivedPercent())
	}
	if w := (&EgressWaiver{Program: EgressWaiverNone, Percent: price(40)}); w.Active() || w.WaivedPercent() != 0 {
		t.Error("none waives")
	}
	if !(PricingConfig{EgressWaiver: g}).HasContract() || (PricingConfig{EgressWaiver: &EgressWaiver{Program: EgressWaiverNone}}).HasContract() {
		t.Error("HasContract")
	}
	for _, ok := range []*EgressWaiver{g, {Program: EgressWaiverNone}, {Program: EgressWaiverGDEW, Percent: price(0)}, {Program: EgressWaiverGDEW, Percent: price(100)}} {
		if err := (PricingConfig{EgressWaiver: ok}).Validate(); err != nil {
			t.Errorf("%+v: %v", ok, err)
		}
	}
	for _, tt := range []struct {
		w    *EgressWaiver
		want string
	}{
		{&EgressWaiver{Program: "free"}, `cost_control.pricing.egress_waiver.program must be gdew or none, not "free"`},
		{&EgressWaiver{Program: EgressWaiverGDEW, Percent: price(100.5)}, "cost_control.pricing.egress_waiver.percent must be from 0 to 100, not 100.5"},
		{&EgressWaiver{Program: EgressWaiverGDEW, Percent: price(-1)}, "not -1"},
		{&EgressWaiver{Program: EgressWaiverGDEW, Percent: price(math.NaN())}, "not NaN"},
	} {
		if err := (PricingConfig{EgressWaiver: tt.w}).Validate(); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%+v: Validate = %v, want %q", tt.w, err, tt.want)
		}
	}
}
