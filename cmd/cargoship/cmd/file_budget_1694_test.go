package cmd

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fileBudgetConfigs are config files that set a budget under cost_control, by
// the key each sets.
var fileBudgetConfigs = []struct{ key, yaml string }{
	{"cost_control.max_monthly_budget", "cost_control:\n  max_monthly_budget: 500\n"},
	{"cost_control.alert_threshold", "cost_control:\n  alert_threshold: 0.8\n"},
	{"cost_control.project_budgets.lab.max_volume_gb", "cost_control:\n  project_budgets:\n    lab:\n      max_volume_gb: 50\n"},
	{"cost_control.global_budget.max_budget", "cost_control:\n  global_budget:\n    max_budget: 1000\n"},
	{"cost_control.budget_periods", "cost_control:\n  budget_periods:\n    - type: monthly\n      max_budget: 100\n"},
}

// TestLoadBudgetGate_RefusesBudgetsInTheConfigFile pins #1694: CargoShip
// doesn't read budgets from the config file, and a budget-checked command
// warned of them and ran with none of them enforced. The gate now refuses, exit
// 2, naming the keys and how to set them in the budget store.
func TestLoadBudgetGate_RefusesBudgetsInTheConfigFile(t *testing.T) {
	for _, c := range fileBudgetConfigs {
		t.Run(c.key, func(t *testing.T) {
			path := unparseableConfigHome(t, c.yaml)
			mgr, err := loadBudgetGate(context.Background(), io.Discard, "upload")
			require.Error(t, err, "a budget in the config file is never enforced, so the gate must refuse")
			assert.Nil(t, mgr)
			assert.True(t, errors.Is(err, ErrUsage), "a usage error, exit 2: %v", err)
			assert.Equal(t, ExitUsage, ExitCode(err))
			for _, want := range []string{"refusing to upload", path, c.key, "cargoship budget set", "--ignore-budget"} {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

// TestLoadBudgetGate_ReadCostControlKeysDontRefuse: the cost_control keys
// CargoShip reads, and an unread key that sets no budget, don't refuse.
func TestLoadBudgetGate_ReadCostControlKeysDontRefuse(t *testing.T) {
	store := filepath.ToSlash(filepath.Join(t.TempDir(), "team.json"))
	unparseableConfigHome(t, "cost_control:\n"+
		"  budget_store_location: '"+store+"'\n"+
		"  require_live_pricing: true\n"+
		"  auto_optimize: true\n"+
		"  pricing:\n    discounts:\n      - name: EDP\n        percent: 5\n")
	mgr, err := loadBudgetGate(context.Background(), io.Discard, "upload")
	require.NoError(t, err)
	assert.NotNil(t, mgr)
}

// TestBudgetSet_RunsWithBudgetsInTheConfigFile: only the budget-checked
// commands refuse. budget set, the way to move a budget out of the file,
// still runs, with the warning every run gives.
func TestBudgetSet_RunsWithBudgetsInTheConfigFile(t *testing.T) {
	var all string
	for _, c := range fileBudgetConfigs {
		all += c.yaml[len("cost_control:\n"):]
	}
	unparseableConfigHome(t, "cost_control:\n"+all)

	var out string
	var err error
	stderr := captureStderr(t, func() { out, err = runRoot(t, "budget", "set", "lab", "--volume", "50") })
	require.NoError(t, err, out)
	assert.Contains(t, stderr, "cost_control in the config file is not read", "the per-run warning stays")
	out, err = runRoot(t, "budget", "status", "lab")
	require.NoError(t, err, out)
}
