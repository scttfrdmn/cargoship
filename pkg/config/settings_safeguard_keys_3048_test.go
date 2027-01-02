package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestReadFileSettings_UnknownSafeguardKeyRefused_3048 pins #3048: a key
// under cost_control or security that CargoShip doesn't read was named in a
// warning, and the run went on. Misspelled, budget_store_location left the
// budget gate enforcing from the default store, require_live_pricing let it
// enforce on table prices, and require_encryption left the writers running
// without a KMS key. Such a key stops every command now, as one under
// cost_control.pricing does (#3022), naming the key and its line.
func TestReadFileSettings_UnknownSafeguardKeyRefused_3048(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		keys       []string
	}{
		{"budget store", "cost_control:\n  budget_stor_location: s3://b/budgets\n", []string{"cost_control.budget_stor_location"}},
		{"live pricing", "cost_control:\n  require_live_prices: true\n", []string{"cost_control.require_live_prices"}},
		{"upload history", "cost_control:\n  upload_history: true\n", []string{"cost_control.upload_history"}},
		{"a mapping", "cost_control:\n  budgets:\n    p1: 5\n", []string{"cost_control.budgets"}},
		{"require_encryption", "security:\n  require_encrypton: true\n", []string{"security.require_encrypton"}},
		{"beside the read key", "security:\n  require_encryption: true\n  enforce_kms: true\n", []string{"security.enforce_kms"}},
		{"through a merge key", "common: &c\n  require_encrypton: true\nsecurity:\n  <<: *c\n",
			[]string{"security.require_encrypton"}},
		{"two of them, both named", "security:\n  require_encrypton: true\ncost_control:\n  budget_stor_location: /b\n",
			[]string{"cost_control.budget_stor_location", "security.require_encrypton"}},
		{"in any case", "Security:\n  Require_Encrypton: true\n", []string{"security.require_encrypton"}},
	} {
		t.Run(tc.name, func(t *testing.T) { assertFileRefusesKeys(t, tc.text, tc.keys...) })
	}
}

// TestReadFileSettings_KnownSafeguardKeysAreRefused_3048 pinned #3048's
// other half: the keys of those sections that were documented, or that
// cargoship-cost reads, were warned about, not refused (the budgets by the
// budget-checked commands, #1694, the security policies by the writers,
// #2318). Since #3171 each is refused by every command. An anchor's key
// that a read key uses through an alias, and an empty section, still read.
func TestReadFileSettings_KnownSafeguardKeysAreRefused_3048(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		keys       []string
		budget     bool
	}{
		{"cargoship-cost's cost_control", "cost_control:\n  max_monthly_budget: 100\n  alert_threshold: 0.8\n" +
			"  active_budget_period_index: 0\n  auto_optimize: true\n  require_approval_over: 50\n" +
			"  reporting:\n    enabled: true\n  project_budgets:\n    p1:\n      max_budget: 5\n" +
			"  global_budget:\n    max_budget: 9\n  budget_periods:\n    - type: monthly\n",
			[]string{"cost_control.active_budget_period_index", "cost_control.alert_threshold",
				"cost_control.auto_optimize", "cost_control.budget_periods", "cost_control.global_budget.max_budget",
				"cost_control.max_monthly_budget", "cost_control.project_budgets.p1.max_budget",
				"cost_control.reporting.enabled", "cost_control.require_approval_over"}, true},
		{"a pricing key beside the read keys", "cost_control:\n  budget_store_location: /b\n  require_live_pricing: true\n" +
			"  upload_history_location: false\n  pricing:\n    currency: USD\n", []string{"cost_control.pricing.currency"}, false},
		{"the security policies", "security:\n  require_encryption: true\n  allowed_regions: [us-east-1]\n" +
			"  allowed_storage_classes: [STANDARD]\n  max_file_size: 1GB\n  blocked_extensions: [.exe]\n",
			[]string{"security.allowed_regions", "security.allowed_storage_classes", "security.blocked_extensions",
				"security.max_file_size"}, false},
		// TestReadFileSettings_TheOldDocsBudgetStays_3048 warned of the global
		// budget docs/guides/config/files.md showed through v0.45.0, and
		// docs/BUDGET.md's period and grant keys.
		{"the old docs' budget", "cost_control:\n  enabled: true\n  max_budget: 10000.0\n" +
			"  alert_threshold: 0.80\n  max_volume_gb: 5000.0\n  volume_alert_threshold: 0.75\n  period_type: monthly\n" +
			"  period_start: \"2025-01-01\"\n  period_end: \"2025-12-31\"\n  grant_name: NIH\n  enable_rollover: false\n",
			[]string{"cost_control.enabled", "cost_control.max_budget", "cost_control.alert_threshold",
				"cost_control.max_volume_gb", "cost_control.volume_alert_threshold", "cost_control.period_type",
				"cost_control.period_start", "cost_control.period_end", "cost_control.grant_name",
				"cost_control.enable_rollover"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertFileRefusesKeys(t, tc.text, tc.keys...)
			_, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			require.Error(t, err)
			if got := strings.Contains(err.Error(), "cargoship budget set"); got != tc.budget {
				t.Errorf("says where a budget is set: %v, want %v: %v", got, tc.budget, err)
			}
		})
	}
	_, err := ReadFileSettings(writeSettingsFile(t, "security:\ncost_control: {}\n"))
	require.NoError(t, err)
	// #3171 review: an anchor outside the sections is a key nothing reads,
	// though a read key aliases it.
	assertFileRefusesKeys(t, "common:\n  enc: &e true\nsecurity:\n  require_encryption: *e\n", "common.enc")
}

// TestReadFileSettings_TheCostToolsExampleIsRefused_3048:
// examples/cost-config.yaml is cargoship-cost's config, not the CLI's
// (#3166: it has no format floor, and is refused as it is). Copied into
// ~/.cargoship.yaml with the floor line added, it was warned about; since
// #3171 its cost_control is refused, as keys CargoShip doesn't read.
func TestReadFileSettings_TheCostToolsExampleIsRefused_3048(t *testing.T) {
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
	_, err = readSettingsFromText(t, string(data))
	assertRefusedKeys(t, err, "cost_control.pricing.use_aws_pricing_api") // #3022's refusal comes first
}
