package config

import (
	"errors"
	"strings"
	"testing"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestReadFileSettings_EgressWaiver: cost_control.pricing.egress_waiver is
// read (#1391), percent 100 by default. A key in it that nothing reads, such
// as cap_percent, is refused (#3022): unread, a cap waived more than it allows.
func TestReadFileSettings_EgressWaiver(t *testing.T) {
	s, err := readSettingsFromText(t, "cost_control:\n  pricing:\n    egress_waiver:\n      program: GDEW\n")
	if err != nil {
		t.Fatal(err)
	}
	if w := s.Pricing.EgressWaiver; w == nil || w.Program != awsconfig.EgressWaiverGDEW || w.Percent != nil || w.WaivedPercent() != 100 {
		t.Errorf("EgressWaiver = %+v", w)
	}
	if len(s.CostControl) != 0 {
		t.Errorf("CostControl = %v, want none", s.CostControl)
	}
	if !strings.Contains(strings.Join(ReadKeys(), ","), "cost_control.pricing.egress_waiver") {
		t.Errorf("ReadKeys() = %v", ReadKeys())
	}

	s, err = readSettingsFromText(t, "cost_control:\n  pricing:\n    egress_waiver: {program: gdew, percent: 60}\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Pricing.EgressWaiver.WaivedPercent(); got != 60 || len(s.CostControl) != 0 {
		t.Errorf("percent %v, unread %v", got, s.CostControl)
	}

	const head = "cost_control:\n  pricing:\n    egress_waiver:"
	for _, tt := range []struct{ text, want string }{
		{head + " gdew\n", "cost_control.pricing.egress_waiver must be a mapping, as {program: gdew, percent: 100}"},
		{head + " {percent: 50}\n", "cost_control.pricing.egress_waiver needs a program: gdew, or none for no waiver"},
		{head + " {program: free-egress}\n", `cost_control.pricing.egress_waiver.program must be gdew or none, not "free-egress"`},
		{head + " {program: gdew, percent: 150}\n", "cost_control.pricing.egress_waiver.percent must be from 0 to 100, not 150"},
		{head + " {program: gdew, percent: \"half\"}\n", `cost_control.pricing.egress_waiver.percent must be a number from 0 to 100, not "half"`},
		{head + "\n      program: GDEW\n      cap_percent: 15\n", "cost_control.pricing.egress_waiver.cap_percent (line 5) is not a key CargoShip reads"},
	} {
		p := writeSettingsFile(t, tt.text)
		if _, err := ReadFileSettings(p); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%q: %v, want %q", tt.text, err, tt.want)
		}
		if err := CheckConfigFile(p); !errors.Is(err, ErrUnreadableConfig) {
			t.Errorf("%q: CheckConfigFile = %v, want ErrUnreadableConfig (exit 2)", tt.text, err)
		}
	}
}
