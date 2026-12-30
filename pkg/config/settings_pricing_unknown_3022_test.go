package config

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// TestReadFileSettings_UnknownPricingKeyRefused_3022 pins #3022: a key under
// cost_control.pricing that nothing reads was dropped, and named only in a
// note that names no key. A misspelled storage_classes in a discount
// (storage_class) made the discount apply to every class, so the budget gate
// under-projected and let through spend it would refuse; config --validate
// said the file was valid. Such a key now stops every command with exit 2,
// naming it and its line, as a value the key can't take does.
func TestReadFileSettings_UnknownPricingKeyRefused_3022(t *testing.T) {
	const head = "cost_control:\n  pricing:\n"
	disc := func(entry string) string { return head + "    discounts:\n      - " + entry + "\n" }
	for _, tt := range []struct {
		name, text string
		want       []string
	}{
		{"discount storage_class", disc("{name: ppa, percent: 50, storage_class: [GLACIER]}"),
			[]string{"cost_control.pricing.discounts[0].storage_class", "line 4", "name, percent, storage_classes, components"}},
		{"discount component", disc("{name: ppa, percent: 50, component: [storage]}"),
			[]string{"cost_control.pricing.discounts[0].component", "name, percent, storage_classes, components"}},
		{"discount note", disc("{name: ppa, percent: 50, note: signed 2026}"),
			[]string{"cost_control.pricing.discounts[0].note"}},
		{"second discount", head + "    discounts:\n      - {name: edp, percent: 5}\n      - name: ppa\n        percent: 9\n        storage_clases: [GLACIER]\n",
			[]string{"cost_control.pricing.discounts[1].storage_clases", "line 7"}},
		{"override rate", head + "    price_overrides:\n      STANDARD:\n        storage_per_gb_mnth: 0.01\n",
			[]string{"cost_control.pricing.price_overrides.STANDARD.storage_per_gb_mnth", "line 5", "storage_per_gb_month, put_per_1000"}},
		{"override rate beside a known one", head + "    price_overrides:\n      glacier: {storage_per_gb_month: 0.003, retreival_per_gb: 0}\n",
			[]string{"cost_control.pricing.price_overrides.glacier.retreival_per_gb"}},
		{"waiver percnt", head + "    egress_waiver:\n      program: gdew\n      percnt: 40\n",
			[]string{"cost_control.pricing.egress_waiver.percnt", "line 5", "program, percent"}},
		{"waiver cap_percent", head + "    egress_waiver: {program: gdew, cap_percent: 15}\n",
			[]string{"cost_control.pricing.egress_waiver.cap_percent"}},
		{"pricing discount", head + "    discount:\n      - {name: edp, percent: 5}\n",
			[]string{"cost_control.pricing.discount", "line 3", "discounts, price_overrides, egress_waiver"}},
		{"pricing price_override", head + "    price_override:\n      GLACIER: {storage_per_gb_month: 0.003}\n",
			[]string{"cost_control.pricing.price_override"}},
		{"pricing through a merge", "base: &b {egress_waivers: {program: gdew}}\n" + head + "    <<: *b\n",
			[]string{"cost_control.pricing.egress_waivers"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := writeSettingsFile(t, tt.text)
			_, err := ReadFileSettings(p)
			if err == nil {
				t.Fatalf("ReadFileSettings took a key nothing reads under cost_control.pricing; want it refused:\n%s", tt.text)
			}
			for _, want := range append(tt.want, p) {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the error doesn't name %q: %v", want, err)
				}
			}
			if err := CheckConfigFile(p); !errors.Is(err, ErrUnreadableConfig) {
				t.Errorf("CheckConfigFile = %v, want ErrUnreadableConfig, so every command refuses with exit 2", err)
			}
		})
	}
}

// TestReadFileSettings_KnownUnreadPricingKeys_3022: the keys under
// cost_control.pricing that are known and not read stay warnings, as before
// #3022: the old discount keys, which each run names with what replaces them
// (#1391), and the cargoship-cost tool's use_aws_pricing_api, currency and
// pricing_cache_duration, which the reference lists as not read. Neither
// widens a price: unread, a discount or a currency changes nothing.
func TestReadFileSettings_KnownUnreadPricingKeys_3022(t *testing.T) {
	s, err := readSettingsFromText(t, `cost_control:
  pricing:
    global_discount: 0.1
    enterprise_discount: {enabled: true, percent: 5}
    use_aws_pricing_api: false
    currency: USD
    pricing_cache_duration: 24h
    discounts:
      - {name: EDP, percent: 5}
`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"cost_control.pricing.currency",
		"cost_control.pricing.enterprise_discount.enabled",
		"cost_control.pricing.enterprise_discount.percent",
		"cost_control.pricing.global_discount",
		"cost_control.pricing.pricing_cache_duration",
		"cost_control.pricing.use_aws_pricing_api",
	}
	if !reflect.DeepEqual(s.CostControl, want) {
		t.Errorf("CostControl = %v\nwant          %v", s.CostControl, want)
	}
	if len(s.Pricing.Discounts) != 1 {
		t.Errorf("Discounts = %+v", s.Pricing.Discounts)
	}
}
