package cmd

import (
	"context"
	"io"
	"os"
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

// budgetRefusalArgs are the commands a budget in the config file is checked
// against: one the budget gate guards, and one it doesn't. SRC is replaced
// with a source directory.
var budgetRefusalArgs = [][]string{
	{"upload", "SRC", "s3://b/p"},
	{"budget", "status"},
}

// withSource returns args with SRC replaced by a directory holding one file.
func withSource(t *testing.T, args []string) []string {
	t.Helper()
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "f.txt"), []byte("x"), 0o600))
	out := make([]string, len(args))
	for i, a := range args {
		if a == "SRC" {
			a = src
		}
		out[i] = a
	}
	return out
}

// TestFileBudgets_StopEveryCommand_1694 pins #1694 as #3171 left it:
// CargoShip doesn't read budgets from the config file. A budget-checked
// command warned of them and ran with none of them enforced, until #1694 made
// the budget gate refuse. Since #3171 every command refuses a key it doesn't
// read, a budget among them, exit 2, naming the key, the file, and that a
// budget is set with budget set.
func TestFileBudgets_StopEveryCommand_1694(t *testing.T) {
	for _, c := range fileBudgetConfigs {
		for _, args := range budgetRefusalArgs {
			t.Run(c.key+" "+args[0], func(t *testing.T) {
				path := unparseableConfigHome(t, c.yaml)
				args := withSource(t, args)
				out, err := runRootAll(t, args...)
				require.Error(t, err, "a budget in the config file is never enforced, so %v must refuse:\n%s", args, out)
				assert.Equal(t, ExitUsage, ExitCode(err), "a usage error, exit 2: %v", err)
				for _, want := range []string{path, c.key + " (line", "cargoship budget set"} {
					assert.Contains(t, err.Error(), want)
				}
			})
		}
	}
}

// TestLoadBudgetGate_ReadCostControlKeysDontRefuse: the cost_control keys
// CargoShip reads don't refuse. auto_optimize, which this file set as an
// unread key that set no budget, is refused since #3171, as every unread key
// is.
func TestLoadBudgetGate_ReadCostControlKeysDontRefuse(t *testing.T) {
	store := filepath.ToSlash(filepath.Join(t.TempDir(), "team.json"))
	unparseableConfigHome(t, "cost_control:\n"+
		"  budget_store_location: '"+store+"'\n"+
		"  require_live_pricing: true\n"+
		"  pricing:\n    discounts:\n      - name: EDP\n        percent: 5\n")
	out, err := runRootAll(t, "config", "--validate")
	require.NoError(t, err, out)
	mgr, err := loadBudgetGate(context.Background(), io.Discard, "upload")
	require.NoError(t, err)
	assert.NotNil(t, mgr)
}

// TestBudgetSet_RefusesBudgetsInTheConfigFile_3171: budget set, which ran
// with budgets in the config file and only warned (#1694), refuses them too
// since #3171, and sets nothing: the way on is to remove them from the file,
// then set each in the budget store.
func TestBudgetSet_RefusesBudgetsInTheConfigFile_3171(t *testing.T) {
	var all string
	for _, c := range fileBudgetConfigs {
		all += c.yaml[len("cost_control:\n"):]
	}
	path := unparseableConfigHome(t, "cost_control:\n"+all)

	out, err := runRootAll(t, "budget", "set", "lab", "--volume", "50")
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "a usage error, exit 2: %v", err)
	for _, want := range []string{path, "cargoship budget set"} {
		assert.Contains(t, err.Error(), want)
	}
	for _, c := range fileBudgetConfigs {
		assert.Contains(t, err.Error(), c.key+" (line")
	}
	assert.NoFileExists(t, os.Getenv("CARGOSHIP_BUDGET_STORE"), "a refused budget set wrote the store")
}
