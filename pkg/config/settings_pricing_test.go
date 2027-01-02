package config

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

func usd(v float64) *float64 { return &v }

// TestReadFileSettings_ContractPricing pins #1391: cost_control.pricing's
// discounts and price_overrides are read, and classes and components
// normalised. A key inside a discount or an override that nothing reads is
// refused (#3022, TestReadFileSettings_UnknownPricingKeyRefused_3022), and,
// since #3171, so are the section's own keys that nothing reads.
func TestReadFileSettings_ContractPricing(t *testing.T) {
	s, err := readSettingsFromText(t, `cost_control:
  budget_store_location: s3://b/budgets
  pricing:
    discounts:
      - name: EDP
        percent: 12.5
      - name: PPA archive
        percent: 20
        storage_classes: [glacier, deep-archive]
        components: [Storage, retrieval]
    price_overrides:
      deep_archive:
        storage_per_gb_month: 0.0008
        put_per_1000: 0
      STANDARD_IA: {}
`)
	if err != nil {
		t.Fatal(err)
	}
	want := awsconfig.PricingConfig{
		Discounts: []awsconfig.Discount{
			{Name: "EDP", Percent: 12.5},
			{Name: "PPA archive", Percent: 20,
				StorageClasses: []awsconfig.StorageClass{awsconfig.StorageClassGlacier, awsconfig.StorageClassDeepArchive},
				Components:     []string{"storage", "retrieval"}},
		},
		PriceOverrides: map[awsconfig.StorageClass]awsconfig.PriceOverride{
			awsconfig.StorageClassDeepArchive: {StoragePerGBMonth: usd(0.0008), PutPer1000: usd(0)},
			awsconfig.StorageClassStandardIA:  {},
		},
	}
	if !reflect.DeepEqual(s.Pricing, want) {
		t.Errorf("Pricing = %+v\nwant      %+v", s.Pricing, want)
	}
	for _, key := range []string{"currency: USD", "global_discount: 0.1"} {
		_, err = readSettingsFromText(t, "cost_control:\n  pricing:\n    "+key+"\n"+
			"    discounts:\n      - name: EDP\n        percent: 12.5\n")
		k, _, _ := strings.Cut(key, ":")
		assertRefusedKeys(t, err, "cost_control.pricing."+k)
	}
}

// TestReadFileSettings_NoContractPricing: a file without cost_control.pricing,
// or with an empty one, sets no contract pricing and refuses nothing.
func TestReadFileSettings_NoContractPricing(t *testing.T) {
	for _, text := range []string{
		"aws:\n  region: us-east-1\n",
		"cost_control:\n  pricing:\n",
		"cost_control:\n  pricing: {}\n",
		"cost_control:\n  pricing:\n    discounts: []\n    price_overrides: {}\n",
		"cost_control:\n  pricing:\n    discounts:\n    price_overrides:\n",
	} {
		s, err := readSettingsFromText(t, text)
		if err != nil {
			t.Fatalf("%q: %v", text, err)
		}
		if s.Pricing.HasContract() {
			t.Errorf("%q: got %+v", text, s)
		}
	}
}

// TestReadFileSettings_ContractPricingRefused: a contract-pricing value
// CargoShip can't use stops the run, as an unparseable file does (#1349). Read
// loosely, it would misstate every cost and the budget enforced on it.
func TestReadFileSettings_ContractPricingRefused(t *testing.T) {
	const head = "cost_control:\n  pricing:\n"
	disc := func(entry string) string { return head + "    discounts:\n      - " + entry + "\n" }
	over := func(body string) string { return head + "    price_overrides:\n" + body }
	tests := []struct {
		name, text, want string
	}{
		{"150%", disc("{name: EDP, percent: 150}"), "cost_control.pricing.discounts[0] (EDP): percent must be at least 0 and below 100, not 150"},
		{"100%", disc("{name: EDP, percent: 100}"), "not 100"},
		{"negative", disc("{name: EDP, percent: -5}"), "not -5"},
		{"a string percent", disc(`{name: EDP, percent: "10"}`), `cost_control.pricing.discounts[0].percent must be a number, as 10 for 10%, not "10"`},
		{"10%", disc("{name: EDP, percent: 10%}"), `not "10%"`},
		{"no percent", disc("{name: EDP}"), "cost_control.pricing.discounts[0] needs a percent"},
		{"no name", disc("{percent: 5}"), "cost_control.pricing.discounts[0] needs a name"},
		{"same name", head + "    discounts:\n      - {name: EDP, percent: 5}\n      - {name: EDP, percent: 6}\n", `two discounts are named "EDP"`},
		{"not a list", head + "    discounts: {name: EDP, percent: 5}\n", "cost_control.pricing.discounts must be a list of discounts"},
		{"entry not a mapping", disc("EDP"), "cost_control.pricing.discounts[0] must be a mapping"},
		{"one class, not a list", disc("{name: x, percent: 5, storage_classes: GLACIER}"), "storage_classes must be a list, as [GLACIER, DEEP_ARCHIVE]"},
		{"unknown class", disc("{name: x, percent: 5, storage_classes: [COLD]}"), `unknown storage class "COLD"`},
		{"unknown component", disc("{name: x, percent: 5, components: [transfer]}"), `unknown component "transfer"`},
		{"egress by class", disc("{name: x, percent: 5, storage_classes: [GLACIER], components: [egress]}"), "egress has no storage class"},
		{"override class", over("      COLD:\n        storage_per_gb_month: 0.001\n"), `cost_control.pricing.price_overrides.COLD: unknown storage class "COLD"`},
		{"override twice", over("      glacier: {storage_per_gb_month: 0.003}\n      GLACIER: {get_per_1000: 0}\n"), "GLACIER is overridden twice"},
		{"negative override", over("      GLACIER: {get_per_1000: -1}\n"), "price_overrides.GLACIER.get_per_1000 must be a price of 0 or more, not -1"},
		{"string override", over("      GLACIER: {get_per_1000: cheap}\n"), `price_overrides.GLACIER.get_per_1000 must be a price in USD, not "cheap"`},
		{"rates not a mapping", over("      GLACIER: 0.003\n"), "price_overrides.GLACIER must be a mapping of rates"},
		{"overrides not a mapping", head + "    price_overrides: [GLACIER]\n", "cost_control.pricing.price_overrides must map a storage class to its rates"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := writeSettingsFile(t, tt.text)
			_, err := ReadFileSettings(p)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ReadFileSettings = %v, want an error containing %q", err, tt.want)
			}
			if !strings.Contains(err.Error(), p) {
				t.Errorf("the error doesn't name the file: %v", err)
			}
			if err := CheckConfigFile(p); !errors.Is(err, ErrUnreadableConfig) {
				t.Errorf("CheckConfigFile = %v, want ErrUnreadableConfig, so every command refuses with exit 2", err)
			}
		})
	}
}

// TestReadKeys_ListContractPricing: config --validate names the contract
// pricing keys among those read.
func TestReadKeys_ListContractPricing(t *testing.T) {
	keys := strings.Join(ReadKeys(), ",")
	for _, k := range []string{"cost_control.pricing.discounts", "cost_control.pricing.price_overrides"} {
		if !strings.Contains(keys, k) {
			t.Errorf("ReadKeys() = %v, want %s", ReadKeys(), k)
		}
	}
}

// TestReadFileSettings_ContractPricingAliases: a discount written through a
// YAML anchor reads as the anchored one. #3171 review: the anchor is on a
// discount, as one under a name nothing reads (edp: &edp) is refused.
func TestReadFileSettings_ContractPricingAliases(t *testing.T) {
	s, err := readSettingsFromText(t, `cost_control:
  pricing:
    discounts: [&edp {name: EDP, percent: 10}, {<<: *edp, name: PPA}]
`)
	if err != nil {
		t.Fatal(err)
	}
	if want := []awsconfig.Discount{{Name: "EDP", Percent: 10}, {Name: "PPA", Percent: 10}}; !reflect.DeepEqual(s.Pricing.Discounts, want) {
		t.Errorf("Discounts = %+v", s.Pricing.Discounts)
	}
	assertFileRefusesKeys(t, "edp: &edp {name: EDP, percent: 10}\ncost_control:\n  pricing:\n    discounts: [*edp]\n",
		"edp.name", "edp.percent")
}
