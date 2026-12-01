package cost

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPerformScheduledTasks_KeepsTotals is #1278. Budgets are cumulative
// (#1247), so the scheduled tasks must never drop recorded spend: they purged
// records older than 365 days, which lowered every total those records were
// part of, in memory and, at the next save, in the store.
func TestPerformScheduledTasks_KeepsTotals(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.SetProjectBudget("p", 100, 0, 0.8, 0.75))

	now := time.Now()
	noon := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location())
	m.GetReporter().RecordCost(CostRecord{JobID: "old", ProjectID: "p", Cost: 40, SizeGB: 4, Currency: "USD", Timestamp: noon.AddDate(-1, 0, -35)})
	m.GetReporter().RecordCost(CostRecord{JobID: "new", ProjectID: "p", Cost: 2, SizeGB: 1, Currency: "USD", Timestamp: noon.AddDate(0, 0, -1)})
	before, err := m.GetProjectBudgetStatus("p")
	require.NoError(t, err)

	require.NoError(t, m.PerformScheduledTasks(context.Background()))
	require.NoError(t, m.saveState())

	reloaded, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	for name, mgr := range map[string]*Manager{"same process": m, "after reload": reloaded} {
		st, err := mgr.GetProjectBudgetStatus("p")
		require.NoError(t, err)
		assert.InDelta(t, 42.0, st.CurrentSpend, 1e-9, "%s: spend", name)
		assert.InDelta(t, 5.0, st.CurrentVolumeGB, 1e-9, "%s: volume", name)
		assert.Equal(t, before.PeriodStart, st.PeriodStart, "%s: period_start", name)
		assert.InDelta(t, 42.0, mgr.totalSpend(), 1e-9, "%s: global spend", name)
	}
}
