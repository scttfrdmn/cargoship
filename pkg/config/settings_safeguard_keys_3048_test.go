package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/floor"
	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestReadFileSettings_UnknownSafeguardKeyRefused_3048 pins #3048: a key
// under cost_control or security that CargoShip doesn't read was named in a
// warning, and the run went on. Misspelled, budget_store_location left the
// budget gate enforcing from the default store, require_live_pricing let it
// enforce on table prices, and require_encryption left the writers running
// without a KMS key. Such a key stops every command now, as one under
// cost_control.pricing does (#3022), naming the key and its line.
func TestReadFileSettings_UnknownSafeguardKeyRefused_3048(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"budget store", "cost_control:\n  budget_stor_location: s3://b/budgets\n",
			"cost_control.budget_stor_location (line 2) is not a key CargoShip reads: cost_control takes " +
				"budget_store_location, require_live_pricing, upload_history_location and pricing"},
		{"live pricing", "cost_control:\n  require_live_prices: true\n", "cost_control.require_live_prices (line 2)"},
		{"upload history", "cost_control:\n  upload_history: true\n", "cost_control.upload_history (line 2)"},
		{"a mapping", "cost_control:\n  budgets:\n    p1: 5\n", "cost_control.budgets (line 2)"},
		{"require_encryption", "security:\n  require_encrypton: true\n",
			"security.require_encrypton (line 2) is not a key CargoShip reads: security takes require_encryption"},
		{"beside the read key", "security:\n  require_encryption: true\n  enforce_kms: true\n",
			"security.enforce_kms (line 3)"},
		{"through a merge key", "common: &c\n  require_encrypton: true\nsecurity:\n  <<: *c\n",
			"security.require_encrypton (line 2, through the alias at line 4)"},
		{"two of them", "security:\n  require_encrypton: true\ncost_control:\n  budget_stor_location: /b\n",
			"cost_control.budget_stor_location (line 4) is not a key CargoShip reads"},
		{"in any case", "Security:\n  Require_Encrypton: true\n", "security.require_encrypton (line 2)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			if err == nil {
				t.Fatalf("ReadFileSettings took a key nothing reads under cost_control or security:\n%s", tc.text)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ReadFileSettings = %v, want it to say %q", err, tc.want)
			}
			if err := CheckConfigFile(writeSettingsFile(t, tc.text)); !errors.Is(err, ErrUnreadableConfig) {
				t.Fatalf("CheckConfigFile = %v, want ErrUnreadableConfig: every command refuses it", err)
			}
		})
	}
	t.Run("two of them, both named", func(t *testing.T) {
		_, err := ReadFileSettings(writeSettingsFile(t,
			"security:\n  require_encrypton: true\ncost_control:\n  budget_stor_location: /b\n"))
		if err == nil || !strings.Contains(err.Error(), "Nor is security.require_encrypton (line 2)") {
			t.Fatalf("ReadFileSettings = %v, want both keys named", err)
		}
	})
}

// TestReadFileSettings_KnownSafeguardKeysStay_3048: the keys of those
// sections that are documented, or that cargoship-cost reads, are warned
// about as before, not refused: its budgets and other cost_control keys,
// which the budget-checked commands refuse (#1694), and the security
// policies nothing enforces, which the writers refuse (#2318). So is an
// anchor's key that a read key uses through an alias, and an empty section.
func TestReadFileSettings_KnownSafeguardKeysStay_3048(t *testing.T) {
	for _, tc := range []struct {
		name, text  string
		costControl []string
		unread      []string
	}{
		{"cargoship-cost's cost_control", "cost_control:\n  max_monthly_budget: 100\n  alert_threshold: 0.8\n" +
			"  active_budget_period_index: 0\n  auto_optimize: true\n  require_approval_over: 50\n" +
			"  reporting:\n    enabled: true\n  project_budgets:\n    p1:\n      max_budget: 5\n" +
			"  global_budget:\n    max_budget: 9\n  budget_periods:\n    - type: monthly\n",
			[]string{"cost_control.active_budget_period_index", "cost_control.alert_threshold",
				"cost_control.auto_optimize", "cost_control.budget_periods", "cost_control.global_budget.max_budget",
				"cost_control.max_monthly_budget", "cost_control.project_budgets.p1.max_budget",
				"cost_control.reporting.enabled", "cost_control.require_approval_over"}, nil},
		{"the read keys", "cost_control:\n  budget_store_location: /b\n  require_live_pricing: true\n" +
			"  upload_history_location: false\n  pricing:\n    currency: USD\n", []string{"cost_control.pricing.currency"}, nil},
		{"the security policies", "security:\n  require_encryption: true\n  allowed_regions: [us-east-1]\n" +
			"  allowed_storage_classes: [STANDARD]\n  max_file_size: 1GB\n  blocked_extensions: [.exe]\n", nil,
			[]string{"security.allowed_regions", "security.allowed_storage_classes", "security.blocked_extensions",
				"security.max_file_size"}},
		{"an anchor a read key uses", "common:\n  enc: &e true\nsecurity:\n  require_encryption: *e\n", nil, nil},
		{"empty sections", "security:\ncost_control: {}\n", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			if err != nil {
				t.Fatalf("ReadFileSettings = %v, want the keys taken", err)
			}
			if !slices.Equal(s.CostControl, tc.costControl) {
				t.Errorf("CostControl = %v, want %v", s.CostControl, tc.costControl)
			}
			if !slices.Equal(s.Unread, tc.unread) {
				t.Errorf("Unread = %v, want %v", s.Unread, tc.unread)
			}
		})
	}
}

// TestCostControlUnreadKeys_AreTheCostTools_3048 keeps costControlReadKeys
// and costControlUnreadKeys the keys of cargoship-cost's cost_control
// (awsconfig.CostControlConfig), and budget_store_location, which the CLI
// alone reads: a key added to the struct is taken by the CLI's reader too,
// not refused, and one removed from it is refused.
func TestCostControlUnreadKeys_AreTheCostTools_3048(t *testing.T) {
	var tool []string
	typ := reflect.TypeFor[awsconfig.CostControlConfig]()
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("yaml"), ",")
		if name != "" && name != "-" {
			tool = append(tool, name)
		}
	}
	want := append(slices.Clone(costControlUnreadKeys), slices.DeleteFunc(slices.Clone(costControlReadKeys),
		func(k string) bool { return k == "budget_store_location" })...)
	slices.Sort(tool)
	slices.Sort(want)
	if !slices.Equal(tool, want) {
		t.Errorf("cargoship-cost's cost_control keys are %v; costControlReadKeys and costControlUnreadKeys, "+
			"less budget_store_location, are %v", tool, want)
	}
}

// TestReadFileSettings_TheOldDocsBudgetStays_3048: the global budget that
// docs/guides/config/files.md showed through v0.45.0, and docs/BUDGET.md's
// period and grant keys, are warned about, not refused (legacyCostControlKeys).
func TestReadFileSettings_TheOldDocsBudgetStays_3048(t *testing.T) {
	s, err := ReadFileSettings(writeSettingsFile(t, "cost_control:\n  enabled: true\n  max_budget: 10000.0\n"+
		"  alert_threshold: 0.80\n  max_volume_gb: 5000.0\n  volume_alert_threshold: 0.75\n  period_type: monthly\n"+
		"  period_start: \"2025-01-01\"\n  period_end: \"2025-12-31\"\n  grant_name: NIH\n  enable_rollover: false\n"))
	if err != nil {
		t.Fatalf("ReadFileSettings = %v, want the old docs' budget warned about, not refused", err)
	}
	if len(s.CostControl) != 10 {
		t.Errorf("CostControl = %v, want each of the 10 keys", s.CostControl)
	}
}

// TestReadFileSettings_TheCostToolsExampleStays_3048: examples/cost-config.yaml,
// cargoship-cost's config, copied into ~/.cargoship.yaml is warned about as
// before, not refused for a key of its cost_control. #3166: it isn't a CLI
// config, so it has no format floor, and is refused as it is; copied with
// the floor line added, its cost_control is warned about.
func TestReadFileSettings_TheCostToolsExampleStays_3048(t *testing.T) {
	path := filepath.Join("..", "..", "examples", "cost-config.yaml")
	_, err := ReadFileSettings(path)
	if !errors.Is(err, floor.ErrBelow) || err.Error() != path+": "+floor.Message+"; add the top-level line `"+
		FloorLine+"` to it" {
		t.Errorf("ReadFileSettings(examples/cost-config.yaml) = %v, want the format floor's refusal", err)
	}
	data, err := os.ReadFile(path) // #nosec G304 -- the repository's own example
	if err != nil {
		t.Fatal(err)
	}
	s, err := readSettingsFromText(t, string(data))
	if err != nil {
		t.Fatalf("ReadFileSettings(examples/cost-config.yaml, with the floor) = %v, want its cost_control warned about", err)
	}
	if len(s.CostControl) == 0 {
		t.Error("its cost_control keys aren't warned about")
	}
}
