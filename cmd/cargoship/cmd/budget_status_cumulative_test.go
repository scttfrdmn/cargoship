package cmd

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestBudgetStatus_IsCumulative is #1247 at the CLI: `budget status` showed a
// monthly period and projected the project's all-time spend to the end of the
// month, while the gate enforces that all-time total with no reset. Text and
// JSON must describe the cumulative total.
func TestBudgetStatus_IsCumulative(t *testing.T) {
	store := filepath.Join(t.TempDir(), "budgets.json")
	t.Setenv("CARGOSHIP_BUDGET_STORE", store)

	// $10 and 1 GB a day for 30 days, the last of them 11 days ago (AddDate,
	// so a DST change can't move a record onto another day).
	now := time.Now()
	first := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location()).AddDate(0, 0, -40)
	state := cost.LedgerState{
		Version: cost.StoreVersion,
		ProjectBudgets: map[string]cargoconfig.ProjectBudget{
			"p1": {ProjectID: "p1", MaxBudget: 1000, MaxVolumeGB: 100, AlertThreshold: 0.8, VolumeAlertThreshold: 0.75},
		},
	}
	for i := 0; i < 30; i++ {
		state.Records = append(state.Records, cost.CostRecord{
			ProjectID: "p1", Cost: 10, SizeGB: 1, Currency: "USD", Timestamp: first.AddDate(0, 0, i),
		})
	}
	doc, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(store, doc, 0o600))

	run := func(args ...string) string {
		t.Helper()
		var err error
		out := captureStdout(t, func() {
			b := NewBudgetCmd()
			b.SetOut(io.Discard)
			b.SetErr(io.Discard)
			b.SetArgs(args)
			err = b.Execute()
		})
		require.NoError(t, err)
		return out
	}

	text := run("status", "p1")
	assert.Contains(t, text, "cumulative")
	assert.Contains(t, text, "since "+first.Format("2006-01-02")+" (41 days)")
	assert.Contains(t, text, "Daily Burn Rate:   $7.32/day")
	assert.Contains(t, text, "Projected in 30d:  $519.51")
	assert.Contains(t, text, "Projected in 30d:  51.95 GB")
	assert.NotContains(t, text, "Projected Total")

	var st map[string]any
	require.NoError(t, json.Unmarshal([]byte(run("status", "p1", "--json")), &st))
	assert.Equal(t, "cumulative", st["period_type"])
	assert.Equal(t, first.Format("2006-01-02"), st["period_start"])
	assert.Equal(t, "", st["period_end"])
	assert.EqualValues(t, 41, st["days_elapsed"])
	assert.EqualValues(t, 41, st["total_days"])
	assert.EqualValues(t, 30, st["projection_days"])
	assert.InDelta(t, 300.0/41, st["daily_burn_rate"], 1e-9)
}
