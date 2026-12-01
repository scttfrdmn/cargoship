package cmd

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// budgetLimits is the four limits `budget set` writes, read back from the store.
type budgetLimits struct {
	cost, volume, costAlert, volumeAlert float64
}

// runBudgetSetCmd runs the `budget` command tree with args and fails the test on
// an error.
func runBudgetSetCmd(t *testing.T, args ...string) string {
	t.Helper()
	var err error
	out := captureStdout(t, func() {
		b := NewBudgetCmd()
		b.SetOut(io.Discard)
		b.SetErr(io.Discard)
		b.SetArgs(args)
		err = b.Execute()
	})
	require.NoError(t, err, "budget %v", args)
	return out
}

// readStoreLimits reads the limits of project (or of the global budget, when
// project is empty) from the local store file at path.
func readStoreLimits(t *testing.T, path, project string) (budgetLimits, cost.LedgerState) {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // test-owned temp path
	require.NoError(t, err)
	var state cost.LedgerState
	require.NoError(t, json.Unmarshal(data, &state))
	if project == "" {
		require.NotNil(t, state.GlobalBudget, "no global budget in the store")
		g := state.GlobalBudget
		return budgetLimits{g.MaxBudget, g.MaxVolumeGB, g.AlertThreshold, g.VolumeAlertThreshold}, state
	}
	p, ok := state.ProjectBudgets[project]
	require.True(t, ok, "no budget for %q in the store", project)
	return budgetLimits{p.MaxBudget, p.MaxVolumeGB, p.AlertThreshold, p.VolumeAlertThreshold}, state
}

// TestBudgetSet_KeepsUnpassedLimits pins #1307: `budget set P --cost N` rebuilt
// the whole budget from the flag values, so every limit not passed fell back to
// its flag default. Raising the cost budget removed the volume quota (0 =
// unlimited) and reset both alert thresholds, which silently turned volume
// enforcement off. The same held for `budget set --global`.
func TestBudgetSet_KeepsUnpassedLimits(t *testing.T) {
	initial := budgetLimits{cost: 25000, volume: 15000, costAlert: 0.9, volumeAlert: 0.85}
	changes := []struct {
		flag  string
		value string
		want  func(budgetLimits) budgetLimits
	}{
		{"--cost", "30000", func(b budgetLimits) budgetLimits { b.cost = 30000; return b }},
		{"--volume", "20000", func(b budgetLimits) budgetLimits { b.volume = 20000; return b }},
		{"--cost-alert", "0.5", func(b budgetLimits) budgetLimits { b.costAlert = 0.5; return b }},
		{"--volume-alert", "0.6", func(b budgetLimits) budgetLimits { b.volumeAlert = 0.6; return b }},
		// 0 is how a limit is cleared on purpose; the others stay.
		{"--volume", "0", func(b budgetLimits) budgetLimits { b.volume = 0; return b }},
		{"--cost", "0", func(b budgetLimits) budgetLimits { b.cost = 0; return b }},
	}
	scopes := []struct {
		name    string
		args    []string
		project string
	}{
		{"project", []string{"clinical-2026"}, "clinical-2026"},
		{"global", []string{"--global"}, ""},
	}
	for _, sc := range scopes {
		for _, ch := range changes {
			t.Run(sc.name+" "+ch.flag+"="+ch.value, func(t *testing.T) {
				store := filepath.Join(t.TempDir(), "budgets.json")
				t.Setenv("CARGOSHIP_BUDGET_STORE", store)

				set := slices.Concat([]string{"set"}, sc.args)
				runBudgetSetCmd(t, slices.Concat(set, []string{
					"--cost", "25000", "--volume", "15000",
					"--cost-alert", "0.9", "--volume-alert", "0.85"})...)
				got, _ := readStoreLimits(t, store, sc.project)
				require.Equal(t, initial, got)

				runBudgetSetCmd(t, slices.Concat(set, []string{ch.flag, ch.value})...)
				got, _ = readStoreLimits(t, store, sc.project)
				assert.Equal(t, ch.want(initial), got,
					"only %s may change; the limits not passed must be kept", ch.flag)
			})
		}
	}
}

// TestBudgetSet_NewBudgetGetsDefaults: a budget that doesn't exist yet takes
// the flag defaults for every limit not passed (#1307 keeps this).
func TestBudgetSet_NewBudgetGetsDefaults(t *testing.T) {
	for _, sc := range []struct {
		name    string
		args    []string
		project string
	}{
		{"project", []string{"p-new"}, "p-new"},
		{"global", []string{"--global"}, ""},
	} {
		t.Run(sc.name, func(t *testing.T) {
			store := filepath.Join(t.TempDir(), "budgets.json")
			t.Setenv("CARGOSHIP_BUDGET_STORE", store)

			out := runBudgetSetCmd(t, slices.Concat([]string{"set"}, sc.args, []string{"--cost", "100"})...)
			got, _ := readStoreLimits(t, store, sc.project)
			assert.Equal(t, budgetLimits{cost: 100, volume: 0, costAlert: 0.8, volumeAlert: 0.75}, got)
			assert.Contains(t, out, "Cost Budget:      $100.00 (alert at 80%)")
			assert.Contains(t, out, "Volume Quota:     unlimited")
		})
	}
}

// TestBudgetSet_KeepsDescription: a limits update keeps the budget's other
// fields, such as a description written into the store (#1307).
func TestBudgetSet_KeepsDescription(t *testing.T) {
	store := filepath.Join(t.TempDir(), "budgets.json")
	t.Setenv("CARGOSHIP_BUDGET_STORE", store)
	doc, err := json.Marshal(cost.LedgerState{
		Version: cost.StoreVersion,
		ProjectBudgets: map[string]cargoconfig.ProjectBudget{
			"p1": {ProjectID: "p1", MaxBudget: 10, MaxVolumeGB: 5, AlertThreshold: 0.9, VolumeAlertThreshold: 0.7, Description: "NSF grant 123"},
		},
		GlobalBudget: &cargoconfig.GlobalBudget{MaxBudget: 1000, MaxVolumeGB: 50, AlertThreshold: 0.6, VolumeAlertThreshold: 0.65, Description: "lab-wide"},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(store, doc, 0o600))

	out := runBudgetSetCmd(t, "set", "p1", "--cost", "20")
	assert.Contains(t, out, "Cost Budget:      $20.00 (alert at 90%)")
	assert.Contains(t, out, "Volume Quota:     5.00 GB (alert at 70%)")
	runBudgetSetCmd(t, "set", "--global", "--volume", "60")

	got, state := readStoreLimits(t, store, "p1")
	assert.Equal(t, budgetLimits{cost: 20, volume: 5, costAlert: 0.9, volumeAlert: 0.7}, got)
	assert.Equal(t, "NSF grant 123", state.ProjectBudgets["p1"].Description)
	got, state = readStoreLimits(t, store, "")
	assert.Equal(t, budgetLimits{cost: 1000, volume: 60, costAlert: 0.6, volumeAlert: 0.65}, got)
	assert.Equal(t, "lab-wide", state.GlobalBudget.Description)
}
