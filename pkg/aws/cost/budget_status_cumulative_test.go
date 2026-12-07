package cost

import (
	"encoding/json"
	"testing"
	"time"
	_ "time/tzdata" // America/Los_Angeles on any runner

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedDailyRecords records cost and sizeGB for project on each of days
// consecutive calendar days from first, generated with AddDate so a DST change
// can't shift a record onto the wrong day (#843).
func seedDailyRecords(m *Manager, project string, first time.Time, days int, cost, sizeGB float64) {
	for i := 0; i < days; i++ {
		m.GetReporter().RecordCost(CostRecord{
			ProjectID: project,
			Cost:      cost,
			SizeGB:    sizeGB,
			Timestamp: first.AddDate(0, 0, i),
			Currency:  "USD",
		})
	}
}

// TestProjectBudgetStatus_IsCumulative is #1247. Enforcement compares a
// project's all-time spend with its budget, and nothing resets, but `budget
// status` presented that spend inside a monthly period: it divided the
// all-time total by the days elapsed this month, so earlier months' spend
// inflated the burn rate and the projection. The status must describe the
// same cumulative total the gate enforces: no monthly period, and rates
// averaged over the project's recorded history.
func TestProjectBudgetStatus_IsCumulative(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.SetProjectBudget("p1", 1000, 100, 0.8, 0.75))

	// $10 and 1 GB a day for 30 days, the last of them 11 days ago: 41 days of
	// history, starting before this month whatever today is.
	now := time.Now()
	first := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location()).AddDate(0, 0, -40)
	seedDailyRecords(m, "p1", first, 30, 10, 1)

	// The status as of that now, which GetProjectBudgetStatus would read
	// again: past midnight, the history would be 42 days (#1918).
	st, err := m.projectBudgetStatusAt("p1", now)
	require.NoError(t, err)

	assert.Equal(t, "cumulative", st.PeriodType, "a project budget never resets, so it has no monthly period")
	assert.Equal(t, first.Format("2006-01-02"), st.PeriodStart, "the history starts at the first record")
	assert.Empty(t, st.PeriodEnd, "a cumulative budget has no end")
	assert.Equal(t, 41, st.DaysElapsed, "calendar days of recorded history, first record to today")
	assert.Equal(t, 41, st.TotalDays)
	assert.Zero(t, st.DaysRemaining)
	doc, err := json.Marshal(st)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(doc, &fields))
	assert.EqualValues(t, 30, fields["projection_days"], "the JSON says how far it projects")

	// The status reports the totals the gate enforces.
	assert.InDelta(t, m.GetReporter().GetProjectCosts("p1"), st.CurrentSpend, 1e-9)
	assert.InDelta(t, m.GetReporter().GetProjectVolume("p1"), st.CurrentVolumeGB, 1e-9)
	assert.InDelta(t, 300.0, st.CurrentSpend, 1e-9)

	assert.InDelta(t, 300.0/41, st.DailyBurnRate, 1e-9, "spend averaged over the history")
	assert.InDelta(t, 300+300.0/41*30, st.ProjectedEOPSpend, 1e-9, "that rate carried 30 days forward")
	assert.False(t, st.WillExceedBudget)
	assert.InDelta(t, 700.0/30, st.TargetDailyRate, 1e-9)

	assert.InDelta(t, 30.0/41, st.DailyVolumeBurnRate, 1e-9)
	assert.InDelta(t, 30+30.0/41*30, st.ProjectedEOPVolume, 1e-9)
	assert.False(t, st.WillExceedVolume)
	assert.InDelta(t, 0.75, st.VolumeAlertThreshold, 1e-9)
}

// TestProjectBudgetStatus_ProjectsOverTheHistory checks the projection warns
// when the history's rate would pass a limit within the projection window, and
// not otherwise.
func TestProjectBudgetStatus_ProjectsOverTheHistory(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	// $300 and 30 GB so far, below both alert thresholds; 41 days at that
	// rate project to about $520 and 52 GB in 30 days.
	require.NoError(t, m.SetProjectBudget("p1", 400, 45, 0.8, 0.75))

	now := time.Now()
	first := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location()).AddDate(0, 0, -40)
	seedDailyRecords(m, "p1", first, 30, 10, 1)

	st, err := m.GetProjectBudgetStatus("p1")
	require.NoError(t, err)
	assert.False(t, st.OverBudget)
	assert.False(t, st.AlertTriggered)
	assert.True(t, st.WillExceedBudget, "projected $%.2f against $400", st.ProjectedEOPSpend)
	assert.False(t, st.OverVolume)
	assert.False(t, st.VolumeAlertTriggered)
	assert.True(t, st.WillExceedVolume, "projected %.2f GB against 45 GB", st.ProjectedEOPVolume)

	alert, err := m.CheckBudgetStatus(t.Context(), "p1")
	require.NoError(t, err)
	require.NotNil(t, alert)
	assert.Equal(t, AlertTypeBudgetProjection, alert.Type)
	assert.Contains(t, alert.Recommendation, "30 days")
}

// TestProjectBudgetStatus_NothingRecorded: a budget set before any upload has
// no history, so no rate and nothing projected, and it still marshals.
func TestProjectBudgetStatus_NothingRecorded(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.SetProjectBudget("p1", 1000, 100, 0.8, 0.75))

	st, err := m.GetProjectBudgetStatus("p1")
	require.NoError(t, err)
	assert.Equal(t, "cumulative", st.PeriodType)
	assert.Empty(t, st.PeriodStart)
	assert.Zero(t, st.DaysElapsed)
	assert.Zero(t, st.TotalDays)
	assert.Zero(t, st.DailyBurnRate)
	assert.Zero(t, st.ProjectedEOPSpend)
	assert.False(t, st.WillExceedBudget)
	assert.False(t, st.WillExceedVolume)
	_, err = json.Marshal(st)
	assert.NoError(t, err)
}

// TestProjectBudgetStatus_HistoryInCalendarDaysAcrossDST: the history spans
// the end of DST in Los Angeles (2026-11-01). From 23:00 on 25 October to
// 00:30 on 2 November is 9 calendar dates but only 7 days and 2.5 hours, so a
// count in 24-hour steps would say 8.
func TestProjectBudgetStatus_HistoryInCalendarDaysAcrossDST(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	isolateBudgetStore(t)
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.SetProjectBudget("p1", 1000, 0, 0.8, 0.75))

	first := time.Date(2026, 10, 25, 23, 0, 0, 0, la)
	seedDailyRecords(m, "p1", first, 8, 9, 0) // 25 Oct to 1 Nov, $72
	now := time.Date(2026, 11, 2, 0, 30, 0, 0, la)

	st, err := m.projectBudgetStatusAt("p1", now)
	require.NoError(t, err)
	assert.Equal(t, "2026-10-25", st.PeriodStart)
	assert.Equal(t, 9, st.DaysElapsed)
	assert.Equal(t, 9, st.TotalDays)
	assert.InDelta(t, 8.0, st.DailyBurnRate, 1e-9)

	// The same history read from UTC starts on the 26th: the dates are the
	// caller's.
	st, err = m.projectBudgetStatusAt("p1", now.UTC())
	require.NoError(t, err)
	assert.Equal(t, "2026-10-26", st.PeriodStart)
	assert.Equal(t, 8, st.DaysElapsed)
}
