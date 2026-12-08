package cost

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// Budget windows in the Manager (#1474): where each budget's window is kept,
// what writes it, and the status that gives it. The CLI's tests pin the
// commands; these pin the library's side.

// TestUpdateProjectBudget_Window: a project's window is its budget's
// budget_period. A new budget gets the month (P2); one that exists keeps its
// window without Window, lifetime and one this build doesn't support
// included (delta 4, kept as found); Window replaces it, keeping a grant
// name and alert threshold; lifetime is no period.
func TestUpdateProjectBudget_Window(t *testing.T) {
	store, _ := localTestStore(t)
	grant := &config.BudgetPeriod{Type: config.BudgetPeriodGrant, GrantName: "NSF-123", AlertThreshold: 0.9}
	writeLegacyStore(t, store, LedgerState{ProjectBudgets: map[string]config.ProjectBudget{
		"old":   {ProjectID: "old", MaxBudget: 10},
		"grant": {ProjectID: "grant", MaxBudget: 10, BudgetPeriod: grant},
	}})
	m := testManager(t, store, nil)
	cost := func(v float64) *float64 { return &v }

	b, err := m.UpdateProjectBudget("new", BudgetLimitsUpdate{MaxBudget: cost(1)})
	require.NoError(t, err)
	assert.Equal(t, withCostLimit(monthlyPeriod(), 1), b.BudgetPeriod, "a new budget's window is the month")

	b, err = m.UpdateProjectBudget("old", BudgetLimitsUpdate{MaxBudget: cost(20)})
	require.NoError(t, err)
	assert.Nil(t, b.BudgetPeriod, "a budget from before windows stays lifetime, with no period written")

	b, err = m.UpdateProjectBudget("grant", BudgetLimitsUpdate{MaxBudget: cost(20)})
	require.NoError(t, err)
	assert.Equal(t, withCostLimit(grant, 20), b.BudgetPeriod,
		"a period this build doesn't support is kept as found, but for its max_budget, the cost limit (#1857 review I1)")
	st, err := m.GetProjectBudgetStatus("grant")
	require.NoError(t, err)
	assert.Equal(t, WindowLifetime, st.Window.Type, "and counts as lifetime")
	assert.Contains(t, st.Window.Unsupported, `a "grant" period isn't supported yet`)
	assert.Equal(t, "NSF-123", st.GrantName)

	b, err = m.UpdateProjectBudget("grant", BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowYearly}})
	require.NoError(t, err)
	assert.Equal(t, &config.BudgetPeriod{Type: config.BudgetPeriodYearly, GrantName: "NSF-123", AlertThreshold: 0.9, MaxBudget: 20}, b.BudgetPeriod)
	assert.Equal(t, 20.0, b.MaxBudget, "a window changes no limit")

	b, err = m.UpdateProjectBudget("grant", BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowLifetime}})
	require.NoError(t, err)
	assert.Nil(t, b.BudgetPeriod)

	reloaded := testManager(t, store, nil)
	for id, want := range map[string]*config.BudgetPeriod{"new": withCostLimit(monthlyPeriod(), 1), "old": nil, "grant": nil} {
		assert.Equal(t, want, reloaded.config.ProjectBudgets[id].BudgetPeriod, "%s, as stored", id)
	}
}

// TestUpdateProjectBudget_PeriodCarriesTheCostLimit is #1857's review I1 in
// the library: a project's period's max_budget is its budget's cost limit,
// kept in step by every update, the window's change, a volume-only change
// and a hand-stored period's included, and 0 for no limit, so a release
// before v0.47.0, which projects against it, projects the budget as its own
// (the compat lane runs them). A refused update changes nothing stored.
func TestUpdateProjectBudget_PeriodCarriesTheCostLimit(t *testing.T) {
	store, _ := localTestStore(t)
	hand := &config.BudgetPeriod{Type: config.BudgetPeriodMonthly, GrantName: "NSF-123", MaxBudget: 99}
	writeLegacyStore(t, store, LedgerState{ProjectBudgets: map[string]config.ProjectBudget{
		"hand": {ProjectID: "hand", MaxBudget: 10, BudgetPeriod: hand},
	}})
	m := testManager(t, store, nil)
	v := func(f float64) *float64 { return &f }
	limit := func(id string) float64 {
		t.Helper()
		p := m.config.ProjectBudgets[id].BudgetPeriod
		require.NotNil(t, p, id)
		return p.MaxBudget
	}
	for _, step := range []struct {
		name, id string
		u        BudgetLimitsUpdate
		want     float64
	}{
		{"a new budget", "p", BudgetLimitsUpdate{MaxBudget: v(1000)}, 1000},
		{"a volume-only change", "p", BudgetLimitsUpdate{MaxVolumeGB: v(5)}, 1000},
		{"a new limit", "p", BudgetLimitsUpdate{MaxBudget: v(250)}, 250},
		{"a new window", "p", BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowQuarterly}}, 250},
		{"no limit", "p", BudgetLimitsUpdate{MaxBudget: v(0)}, 0},
		{"a new budget with no limit", "v", BudgetLimitsUpdate{MaxVolumeGB: v(5)}, 0},
		{"a hand-stored period", "hand", BudgetLimitsUpdate{MaxVolumeGB: v(5)}, 10},
	} {
		_, err := m.UpdateProjectBudget(step.id, step.u)
		require.NoError(t, err, step.name)
		assert.Equal(t, step.want, limit(step.id), "%s: the period's max_budget is the cost limit", step.name)
	}
	assert.Equal(t, "NSF-123", m.config.ProjectBudgets["hand"].BudgetPeriod.GrantName, "the rest of a hand-stored period is kept")

	_, err := m.UpdateProjectBudget("p", BudgetLimitsUpdate{MaxBudget: v(7), AlertThreshold: v(2)})
	require.Error(t, err)
	assert.Equal(t, 0.0, limit("p"), "a refused update changes nothing stored")

	reloaded := testManager(t, store, nil)
	assert.Equal(t, 10.0, reloaded.config.ProjectBudgets["hand"].BudgetPeriod.MaxBudget, "as stored")
}

// TestUpdateGlobalBudget_Window: the global budget's window is the accrual
// ledger's global_period. A new budget gets the month, replacing whatever
// one no budget had; one that exists keeps its own without Window.
func TestUpdateGlobalBudget_Window(t *testing.T) {
	store, sibling := localTestStore(t)
	require.NoError(t, os.WriteFile(sibling, []byte(`{"format":1,"global_period":{"type":"yearly","max_budget":0,"alert_threshold":0}}`), 0o600))
	m := testManager(t, store, nil)
	assert.Nil(t, m.GetGlobalTeamBudgetStatus().Window, "a global_period with no global budget is ignored")
	cost := func(v float64) *float64 { return &v }

	_, err := m.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: cost(100)})
	require.NoError(t, err)
	assert.Equal(t, monthlyPeriod(), readAccrualDoc(t, sibling).GlobalPeriod, "a new budget's month replaces it")
	assert.Equal(t, WindowMonthly, m.GetGlobalTeamBudgetStatus().Window.Type)

	_, err = m.UpdateGlobalBudget(BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowFixed, First: day(2026, 7, 1), Last: day(2027, 6, 30)}})
	require.NoError(t, err)
	_, err = m.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: cost(200)})
	require.NoError(t, err)
	reloaded := testManager(t, store, nil)
	st := reloaded.GetGlobalTeamBudgetStatus()
	assert.Equal(t, 200.0, st.MaxBudget)
	assert.Equal(t, &BudgetWindowStatus{Type: WindowFixed, Start: "2026-07-01", End: "2027-06-30", EndInclusive: true, Timezone: "UTC", Enforced: true}, st.Window,
		"kept without Window, as a reload reads it")
	require.NotNil(t, st.WindowAccrued)

	_, err = m.UpdateGlobalBudget(BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowLifetime}})
	require.NoError(t, err)
	assert.Nil(t, readAccrualDoc(t, sibling).GlobalPeriod, "lifetime is no global_period")
}

// TestUpdateGlobalBudget_WindowFailures is #1474's delta 5: the limits are
// written first and then the window. A window whose write fails leaves the
// limits saved, and says so (*GlobalWindowError); an explicit window on a
// ledger that can't be used saves nothing (ErrGlobalWindowUnsaved); a new
// budget with no window on such a ledger is saved with none.
func TestUpdateGlobalBudget_WindowFailures(t *testing.T) {
	cost := func(v float64) *float64 { return &v }
	t.Run("the window's write fails", func(t *testing.T) {
		store, sibling := localTestStore(t)
		var log bytes.Buffer
		m := testManager(t, store, &log)
		m.accrual.store = &flakyAccrualStore{accrualStore: m.accrual.store, fail: 1}
		_, err := m.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: cost(100), Window: &WindowSpec{Type: WindowQuarterly}})
		var we *GlobalWindowError
		require.ErrorAs(t, err, &we)
		assert.Equal(t, WindowSpec{Type: WindowQuarterly}, we.Window)
		assert.Equal(t, 100.0, we.Budget.MaxBudget)
		assert.Contains(t, err.Error(), "the global budget's limits were saved, but its window (quarterly) wasn't: dial tcp: connection reset")
		assert.Contains(t, log.String(), "connection reset", "warned of")
		limits, _, lerr := store.Load()
		require.NoError(t, lerr)
		require.NotNil(t, limits.GlobalBudget, "the limits were saved first")
		assert.Equal(t, 100.0, limits.GlobalBudget.MaxBudget)
		assert.NoFileExists(t, sibling, "the window wasn't")

		_, err = m.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: cost(100), Window: &WindowSpec{Type: WindowQuarterly}})
		require.NoError(t, err, "the retry")
		assert.Equal(t, &config.BudgetPeriod{Type: config.BudgetPeriodQuarterly}, readAccrualDoc(t, sibling).GlobalPeriod)
	})
	t.Run("a new budget's month fails", func(t *testing.T) {
		store, _ := localTestStore(t)
		m := testManager(t, store, nil)
		m.accrual.store = &flakyAccrualStore{accrualStore: m.accrual.store, fail: 1}
		_, err := m.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: cost(100)})
		var we *GlobalWindowError
		require.ErrorAs(t, err, &we)
		assert.Equal(t, WindowSpec{Type: WindowMonthly}, we.Window, "the window a retry must name")
		assert.Equal(t, WindowLifetime, m.GetGlobalTeamBudgetStatus().Window.Type, "meanwhile the window is lifetime")
	})
	for _, tc := range []struct {
		name   string
		ledger string
	}{
		{"unreadable", "{not json"},
		{"a newer format's", `{"format": 2}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, sibling := localTestStore(t)
			require.NoError(t, os.WriteFile(sibling, []byte(tc.ledger), 0o600))
			m := testManager(t, store, nil)
			_, err := m.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: cost(100), Window: &WindowSpec{Type: WindowMonthly}})
			require.ErrorIs(t, err, ErrGlobalWindowUnsaved)
			assert.NoFileExists(t, store.path, "nothing was saved")
			assert.Nil(t, m.config.GlobalBudget, "nor kept")

			_, err = m.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: cost(100)})
			require.NoError(t, err, "a new budget with no window is saved")
			st := m.GetGlobalTeamBudgetStatus()
			assert.Equal(t, WindowUnknown, st.Window.Type, "its window is the ledger's, which can't be read")
			assert.NotEmpty(t, st.Window.Unavailable)
			assert.Nil(t, st.WindowAccrued)
			data, rerr := os.ReadFile(sibling)
			require.NoError(t, rerr)
			assert.Equal(t, tc.ledger, string(data), "the ledger is kept as found")
		})
	}
	t.Run("from the mirror", func(t *testing.T) {
		isolateBudgetStore(t)
		f := newFakeS3()
		m := testManager(t, newTestS3Store(f), nil)
		m.accrual.mirror = true
		_, err := m.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: cost(100), Window: &WindowSpec{Type: WindowMonthly}})
		require.ErrorIs(t, err, ErrGlobalWindowUnsaved)
		require.ErrorIs(t, err, errAccrualFromMirror)
	})
	t.Run("no ledger store", func(t *testing.T) {
		isolateBudgetStore(t)
		m := testManager(t, nil, nil)
		m.accrual = nil
		_, err := m.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: cost(100), Window: &WindowSpec{Type: WindowYearly}})
		require.NoError(t, err, "a book with no store keeps the window in memory")
		assert.Equal(t, WindowYearly, m.GetGlobalTeamBudgetStatus().Window.Type)
	})
}

// TestBudgetStatus_WindowOnTheStoresClock: the window that holds now is
// picked on the store's clock, S3's Date, so every host picks the same one
// at a boundary; this host's clock is years from it.
func TestBudgetStatus_WindowOnTheStoresClock(t *testing.T) {
	isolateBudgetStore(t)
	client := substrateS3At(t, storeTime)
	m := testManager(t, newS3Store(context.Background(), client, "accrual-test", "team/", nil), nil)
	cost := func(v float64) *float64 { return &v }
	_, err := m.UpdateProjectBudget("p", BudgetLimitsUpdate{MaxBudget: cost(100), Window: &WindowSpec{Type: WindowQuarterly}})
	require.NoError(t, err)
	_, err = m.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: cost(100)})
	require.NoError(t, err)

	reloaded := testManager(t, newS3Store(context.Background(), client, "accrual-test", "team/", nil), nil)
	st, err := reloaded.GetProjectBudgetStatus("p")
	require.NoError(t, err)
	assert.Equal(t, "2035-01-01", st.Window.Start, "the store's quarter")
	assert.Equal(t, "2035-03-31", st.Window.End)
	g := reloaded.GetGlobalTeamBudgetStatus()
	assert.Equal(t, WindowMonthly, g.Window.Type, "meta.json's global_period")
	assert.Equal(t, "2035-01-01", g.Window.Start, "the store's month")
	assert.Equal(t, "2035-01-31", g.Window.End)
}

// TestBudgetStatus_WindowAccrued: a project's status gives what the
// accrual ledger accrued in its window, beside the cumulative figures it
// is enforced on, unchanged; with the ledger unreadable, why it can't.
//
// What accrued is read at the status's own now, which the test can't read at
// the same instant: 100 GiB of STANDARD accrues about 9e-7 USD a second, so
// a millisecond apart is 1e-9 (#1904). That now is the store's clock, which
// for a local store is this host's as its read stamped it, while building the
// manager: up to milliseconds behind this host's when the status reads it. So
// it lies between t0, before the manager is built, and t1, after the status,
// and so does what accrued to it, in the one window both are in.
func TestBudgetStatus_WindowAccrued(t *testing.T) {
	store, sibling := localTestStore(t)
	old := legacyRecord("old", "p", "STANDARD", 100*gib, time.Now().AddDate(0, -3, 0))
	writeLegacyStore(t, store, LedgerState{
		ProjectBudgets: map[string]config.ProjectBudget{"p": {ProjectID: "p", MaxBudget: 1000, BudgetPeriod: monthlyPeriod()}},
		Records:        []CostRecord{old},
	})
	t0 := time.Now()
	m := testManager(t, store, nil)
	st, err := m.GetProjectBudgetStatus("p")
	require.NoError(t, err)
	t1 := time.Now()
	assert.Equal(t, periodCumulative, st.PeriodType, "what is enforced is unchanged")
	assert.InDelta(t, old.Cost, st.CurrentSpend, 1e-12)
	require.NotNil(t, st.WindowAccrued)
	w, _ := WindowOf(monthlyPeriod(), t0)
	if w1, _ := WindowOf(monthlyPeriod(), t1); !w1.Start.Equal(w.Start) {
		t.Skipf("the month turned during the test, from %s to %s", w.Start, w1.Start)
	}
	assert.Equal(t, w.Start.Format(time.DateOnly), st.Window.Start, "the window the bounds are in")
	l := m.AccrualLedger()
	lo, hi := l.ProjectCost("p", w.Start, t0).Total(), l.ProjectCost("p", w.Start, t1).Total()
	got := st.WindowAccrued.NetCost
	assert.True(t, lo.NetCost <= got && got <= hi.NetCost,
		"the ledger's cost in the month so far: %.15g, between %.15g at t0 and %.15g at t1", got, lo.NetCost, hi.NetCost)
	assert.Positive(t, st.WindowAccrued.NetCost)
	assert.True(t, st.Window.Enforced, "the gate enforces it (#1475)")

	require.NoError(t, os.WriteFile(sibling, []byte("{not json"), 0o600))
	broken := testManager(t, store, nil)
	st, err = broken.GetProjectBudgetStatus("p")
	require.NoError(t, err)
	assert.Equal(t, WindowMonthly, st.Window.Type, "a project's window is in its budget, which is readable")
	assert.Nil(t, st.WindowAccrued)
	assert.True(t, errors.Is(broken.accrual.problem, ErrBudgetStoreCorrupt))
	assert.Contains(t, st.Window.Unavailable, "budgets.accrual.json")
}
