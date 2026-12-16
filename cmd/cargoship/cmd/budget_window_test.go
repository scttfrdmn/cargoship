package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// Budget windows at the CLI (#1474): `budget set --period`, and the window
// status, list and set print. The budget gate enforces a cost budget on its
// window (#1475), so no line says it isn't enforced.

// windowStore is a local budget store of t's own, named by
// CARGOSHIP_BUDGET_STORE, and its accrual ledger's sibling file.
func windowStore(t *testing.T) (store, sibling string) {
	t.Helper()
	dir := t.TempDir()
	store = filepath.Join(dir, "budgets.json")
	t.Setenv("CARGOSHIP_BUDGET_STORE", store)
	return store, filepath.Join(dir, "budgets.accrual.json")
}

// storedProjectPeriod is project's budget_period as the local store at path
// holds it, the raw JSON, or "" for none.
func storedProjectPeriod(t *testing.T, path, project string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // test-owned temp path
	require.NoError(t, err)
	var doc struct {
		ProjectBudgets map[string]map[string]json.RawMessage `json:"project_budgets"`
	}
	require.NoError(t, json.Unmarshal(data, &doc))
	b, ok := doc.ProjectBudgets[project]
	require.True(t, ok, "no budget for %q in the store", project)
	return string(b["budget_period"])
}

// storedGlobalPeriod is the global budget's window as the accrual ledger's
// sibling file holds it, the raw JSON, or "" for none.
func storedGlobalPeriod(t *testing.T, sibling string) string {
	t.Helper()
	data, err := os.ReadFile(sibling) //nolint:gosec // test-owned temp path
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	require.NoError(t, err)
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &doc))
	return string(doc["global_period"])
}

// assertPeriod checks a stored period, raw JSON, against want, "" for none.
func assertPeriod(t *testing.T, want, got, msg string) {
	t.Helper()
	if want == "" {
		assert.Empty(t, got, msg)
		return
	}
	if assert.NotEmpty(t, got, msg) {
		assert.JSONEq(t, want, got, msg)
	}
}

// The periods `budget set` stores, as formats of their max_budget: a
// project's cost limit (#1857 review I1: a release before v0.47.0 projects
// against it), and 0 in the global budget's, which no release reads. Their
// alert_threshold is 0, so every release's threshold fallback sees nothing.
const (
	monthlyJSON   = `{"type":"monthly","max_budget":%v,"alert_threshold":0}`
	quarterlyJSON = `{"type":"quarterly","max_budget":%v,"alert_threshold":0}`
	yearlyJSON    = `{"type":"yearly","max_budget":%v,"alert_threshold":0}`
	grantJSON     = `{"type":"custom","start_date":"2026-07-01T00:00:00Z","end_date":"2027-06-30T00:00:00Z","max_budget":%v,"alert_threshold":0}`
)

// withMax is period, one of the formats above, with maxBudget.
func withMax(period string, maxBudget float64) string { return fmt.Sprintf(period, maxBudget) }

// thisMonth is the calendar month at t, as `budget set` prints it, at the
// command's start and end: a test that crosses a month's end takes either.
func thisMonth(at time.Time) string {
	at = at.UTC()
	first := time.Date(at.Year(), at.Month(), 1, 0, 0, 0, 0, time.UTC)
	return first.Format(time.DateOnly) + " to " + first.AddDate(0, 1, -1).Format(time.DateOnly)
}

// assertThisMonth checks out names the month that held before or after.
func assertThisMonth(t *testing.T, out, prefix string, before time.Time) {
	t.Helper()
	a, b := prefix+thisMonth(before), prefix+thisMonth(time.Now())
	assert.True(t, strings.Contains(out, a) || strings.Contains(out, b), "%q or %q in:\n%s", a, b, out)
}

// TestBudgetSet_PeriodRefusals pins #1474's usage errors: each exits 2,
// says what is wrong and what is supported, and writes nothing. A period the
// store can hold but this build doesn't support (P12) is refused, and so is
// custom, the stored name of fixed.
func TestBudgetSet_PeriodRefusals(t *testing.T) {
	const supported = "use monthly, quarterly, yearly (or annual), fixed (with --start and --end) or lifetime"
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"unknown", []string{"--period", "fortnightly"}, `--period "fortnightly" is not a budget window; ` + supported},
		{"daily", []string{"--period", "daily"}, "--period daily is not supported yet; " + supported},
		{"weekly", []string{"--period", "weekly"}, "--period weekly is not supported yet; " + supported},
		{"fiscal_year", []string{"--period", "fiscal_year"}, "--period fiscal_year is not supported yet; " + supported},
		{"grant", []string{"--period", "grant"}, "--period grant is not supported yet; " + supported},
		{"custom", []string{"--period", "custom"}, "--period custom is how a fixed window is stored; use --period fixed --start YYYY-MM-DD --end YYYY-MM-DD"},
		{"dates without fixed", []string{"--period", "monthly", "--start", "2026-07-01"}, "--start and --end apply only to --period fixed, not --period monthly"},
		{"dates without a period", []string{"--start", "2026-07-01", "--end", "2027-06-30"}, "--start and --end set a fixed window: pass --period fixed with them"},
		{"fixed without --end", []string{"--period", "fixed", "--start", "2026-07-01"}, "--period fixed needs both --start and --end (YYYY-MM-DD, UTC)"},
		{"fixed without --start", []string{"--period", "fixed", "--end", "2027-06-30"}, "--period fixed needs both --start and --end (YYYY-MM-DD, UTC)"},
		{"reversed", []string{"--period", "fixed", "--start", "2027-07-01", "--end", "2027-06-30"}, "--start 2027-07-01 is after --end 2027-06-30"},
		{"not a date", []string{"--period", "fixed", "--start", "2026-7-1", "--end", "2027-06-30"}, `--start "2026-7-1" is not a date (YYYY-MM-DD, UTC)`},
		{"no such day", []string{"--period", "fixed", "--start", "2026-07-01", "--end", "2027-02-29"}, `--end "2027-02-29" is not a date (YYYY-MM-DD, UTC)`},
		{"empty period", []string{"--period", ""}, "--period needs a value"},
	} {
		for _, scope := range []string{"p1", "--global"} {
			t.Run(tc.name+" "+scope, func(t *testing.T) {
				store, sibling := windowStore(t)
				err := runForError(t, slices.Concat([]string{"budget", "set", scope, "--cost", "100"}, tc.args)...)
				require.Error(t, err)
				assert.Equal(t, ExitUsage, ExitCode(err), "a usage error, exit 2: %v", err)
				assert.Contains(t, err.Error(), tc.want)
				assert.NoFileExists(t, store, "nothing is written")
				assert.NoFileExists(t, sibling, "nothing is written")
			})
		}
	}
}

// TestBudgetSet_StoresTheProjectsWindow: a project's window is its budget's
// budget_period (#1474). A new budget gets the calendar month (P2), each
// --period is stored as the design has it, and the command prints the
// window it applied, which the gate enforces (#1475): no caveat says it isn't.
func TestBudgetSet_StoresTheProjectsWindow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		stored string
		prints string // "" for this month's line
	}{
		{"new budget", nil, withMax(monthlyJSON, 100), ""},
		{"monthly", []string{"--period", "monthly"}, withMax(monthlyJSON, 100), ""},
		{"quarterly", []string{"--period", "quarterly"}, withMax(quarterlyJSON, 100), "$100.00 per calendar quarter (UTC); this quarter: "},
		{"yearly", []string{"--period", "yearly"}, withMax(yearlyJSON, 100), "$100.00 per calendar year (UTC); this year: "},
		{"annual", []string{"--period", "Annual"}, withMax(yearlyJSON, 100), "$100.00 per calendar year (UTC); this year: "},
		{"fixed", []string{"--period", "fixed", "--start", "2026-07-01", "--end", "2027-06-30"}, withMax(grantJSON, 100),
			"Window:           $100.00 for 2026-07-01 to 2027-06-30 inclusive (UTC)"},
		// #1857 review nit 2: both days are counted, so one day is a window.
		{"one day", []string{"--period", "fixed", "--start", "2027-06-30", "--end", "2027-06-30"},
			`{"type":"custom","start_date":"2027-06-30T00:00:00Z","end_date":"2027-06-30T00:00:00Z","max_budget":100,"alert_threshold":0}`,
			"Window:           $100.00 for 2027-06-30 to 2027-06-30 inclusive (UTC)"},
		{"lifetime", []string{"--period", "lifetime"}, "",
			"Window:           $100.00 over its lifetime, nothing recorded yet; `budget set --period monthly -- p1` to cap a month"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, sibling := windowStore(t)
			before := time.Now()
			out := runBudgetSetCmd(t, slices.Concat([]string{"set", "p1", "--cost", "100"}, tc.args)...)
			t.Log(out)
			assertPeriod(t, tc.stored, storedProjectPeriod(t, store, "p1"), "the stored budget_period")
			if tc.prints == "" {
				assertThisMonth(t, out, "Window:           $100.00 per calendar month (UTC); this month: ", before)
			} else {
				assert.Contains(t, out, tc.prints)
			}
			assert.NotContains(t, out, "not enforced")
			assert.NotContains(t, out, "as before")
			assert.NoFileExists(t, sibling, "a project's window is in its budget, not the accrual ledger")
		})
	}
}

// TestBudgetSet_AnExistingBudgetKeepsItsWindow: without --period a budget
// keeps its window, lifetime included: only a new budget gets the month.
func TestBudgetSet_AnExistingBudgetKeepsItsWindow(t *testing.T) {
	store, _ := windowStore(t)
	runBudgetSetCmd(t, "set", "p1", "--cost", "100", "--period", "quarterly")
	runBudgetSetCmd(t, "set", "p1", "--cost", "200")
	assertPeriod(t, withMax(quarterlyJSON, 200), storedProjectPeriod(t, store, "p1"), "kept, with the new cost limit")
	runBudgetSetCmd(t, "set", "p1", "--period", "lifetime")
	assertPeriod(t, "", storedProjectPeriod(t, store, "p1"), "lifetime is no period")
	out := runBudgetSetCmd(t, "set", "p1", "--volume", "5")
	assertPeriod(t, "", storedProjectPeriod(t, store, "p1"), "a lifetime budget stays lifetime")
	assert.Contains(t, out, "Window:           $200.00 over its lifetime")
	limits, _ := readStoreLimits(t, store, "p1")
	assert.Equal(t, budgetLimits{cost: 200, volume: 5, costAlert: 0.8, volumeAlert: 0.75}, limits, "--period changes no limit")
}

// TestBudgetSet_LifetimeSaysWhatItDrops is #1857's review nit 3: a lifetime
// window is stored as no period (a release before v0.52.0 can't read a
// period that says lifetime), so `--period lifetime` drops a hand-stored
// period's grant name and alert threshold, which status reads, and says
// exactly which. A period with neither drops nothing, and says nothing.
func TestBudgetSet_LifetimeSaysWhatItDrops(t *testing.T) {
	store, _ := windowStore(t)
	doc, err := json.Marshal(cost.LedgerState{
		Version: cost.StoreVersion,
		ProjectBudgets: map[string]cargoconfig.ProjectBudget{
			"hand": {ProjectID: "hand", MaxBudget: 100, AlertThreshold: 0.8, VolumeAlertThreshold: 0.75,
				BudgetPeriod: &cargoconfig.BudgetPeriod{Type: cargoconfig.BudgetPeriodMonthly, GrantName: "NSF-123", AlertThreshold: 0.9}},
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(store, doc, 0o600))
	runBudgetSetCmd(t, "set", "plain", "--cost", "100")

	out := runBudgetSetCmd(t, "set", "hand", "--period", "lifetime")
	t.Log(out)
	assert.Contains(t, out, `   Dropped:          the stored period's grant_name "NSF-123" and alert_threshold 0.9 (a lifetime window is stored as no period)`)
	assertPeriod(t, "", storedProjectPeriod(t, store, "hand"), "lifetime is no period")

	out = runBudgetSetCmd(t, "set", "plain", "--period", "lifetime")
	assert.NotContains(t, out, "Dropped:", "a period with no grant name or threshold drops nothing it says")
	out = runBudgetSetCmd(t, "set", "hand", "--period", "lifetime")
	assert.NotContains(t, out, "Dropped:", "a lifetime budget has nothing to drop")
}

// TestGlobalWindowFailure_NumbersInDecimal is #1857's review nit 1: the
// retry command gives each number in decimal, as typed, not as pflag prints
// it (1e+06), so the command can be read and pasted as it is.
func TestGlobalWindowFailure_NumbersInDecimal(t *testing.T) {
	var store string
	cmd := newBudgetSetCmd(&store)
	require.NoError(t, cmd.ParseFlags([]string{"--global", "--cost", "1000000", "--volume", "2500000.5", "--cost-alert", "0.000001"}))
	err := globalWindowFailure(cmd, &cost.GlobalWindowError{
		Budget: cargoconfig.GlobalBudget{MaxBudget: 1000000, MaxVolumeGB: 2500000.5},
		Window: cost.WindowSpec{Type: cost.WindowMonthly}, Err: errors.New("cargoship-test failure"),
	}, nil)
	assert.Contains(t, err.Error(),
		"Retry with: cargoship budget set --global --period monthly --cost 1000000 --volume 2500000.5 --cost-alert 0.000001")
	assert.Contains(t, err.Error(), "(cost $1000000.00, volume 2500000.50 GB)")
}

// TestBudgetSet_StoresTheGlobalWindow: the global budget's window is the
// accrual ledger's global_period (R2: no new meaning in global.json). A new
// global budget gets the month, which replaces a global_period no budget
// had; one that exists keeps its own.
func TestBudgetSet_StoresTheGlobalWindow(t *testing.T) {
	t.Run("new", func(t *testing.T) {
		store, sibling := windowStore(t)
		require.NoError(t, os.WriteFile(sibling, []byte(`{"format":1,"global_period":`+withMax(yearlyJSON, 0)+`}`), 0o600))
		before := time.Now()
		out := runBudgetSetCmd(t, "set", "--global", "--cost", "100")
		assertPeriod(t, withMax(monthlyJSON, 0), storedGlobalPeriod(t, sibling), "a new global budget's window replaces the one no budget had")
		assertThisMonth(t, out, "Window:           $100.00 per calendar month (UTC); this month: ", before)
		assert.NotContains(t, out, "not enforced")
		data, err := os.ReadFile(store) //nolint:gosec // test-owned temp path
		require.NoError(t, err)
		assert.NotContains(t, string(data), "period", "global.json's budget holds no window")
	})
	t.Run("set and kept", func(t *testing.T) {
		_, sibling := windowStore(t)
		runBudgetSetCmd(t, "set", "--global", "--cost", "100", "--period", "fixed", "--start", "2026-07-01", "--end", "2027-06-30")
		assertPeriod(t, withMax(grantJSON, 0), storedGlobalPeriod(t, sibling), "fixed")
		out := runBudgetSetCmd(t, "set", "--global", "--volume", "50")
		assertPeriod(t, withMax(grantJSON, 0), storedGlobalPeriod(t, sibling), "kept without --period")
		assert.Contains(t, out, "Window:           $100.00 for 2026-07-01 to 2027-06-30 inclusive (UTC)")
		runBudgetSetCmd(t, "set", "--global", "--period", "lifetime")
		assertPeriod(t, "", storedGlobalPeriod(t, sibling), "lifetime is no global_period")
		out = runBudgetSetCmd(t, "set", "--global", "--cost", "300")
		assertPeriod(t, "", storedGlobalPeriod(t, sibling), "a lifetime global budget stays lifetime")
		assert.Contains(t, out, "Window:           $300.00 over its lifetime, nothing recorded yet; `budget set --global --period monthly` to cap a month")
	})
}

// TestBudget_APreWindowStoreIsLifetime is the migration from a store written
// before windows (P3, P4, delta 2): its budgets have no period, so each is
// lifetime, counted from the first record. status and list say so on every
// line, with the command that caps a month, and nothing is written: not the
// store, and not the accrual ledger. A limits update writes no period.
func TestBudget_APreWindowStoreIsLifetime(t *testing.T) {
	store, sibling := windowStore(t)
	first := time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)
	state := cost.LedgerState{
		Version: cost.StoreVersion,
		ProjectBudgets: map[string]cargoconfig.ProjectBudget{
			"p1": {ProjectID: "p1", MaxBudget: 1000, AlertThreshold: 0.8, VolumeAlertThreshold: 0.75},
		},
		GlobalBudget: &cargoconfig.GlobalBudget{MaxBudget: 5000, AlertThreshold: 0.8, VolumeAlertThreshold: 0.75},
		Records: []cost.CostRecord{{
			Timestamp: first, Operation: "upload", Service: "s3", Region: "us-east-1", StorageClass: "STANDARD",
			SizeBytes: 100 << 30, SizeGB: 100, Cost: 2.3, OriginalCost: 2.3, Currency: "USD", ProjectID: "p1", JobID: "j1",
		}},
	}
	doc, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(store, doc, 0o600))
	const lifetime = "lifetime, since 2026-03-04 (UTC); `budget set --period monthly -- p1` to cap a month"

	var st map[string]any
	require.NoError(t, json.Unmarshal([]byte(runBudgetSetCmd(t, "status", "p1", "--json")), &st))
	assert.Equal(t, "cumulative", st["period_type"], "the cumulative figures are unchanged")
	assert.InDelta(t, 2.3, st["current_spend"], 1e-9, "the cumulative figures are unchanged")
	w, ok := st["window"].(map[string]any)
	require.True(t, ok, "status --json has the window: %v", st)
	assert.Equal(t, map[string]any{"type": "lifetime", "start": "2026-03-04", "end_inclusive": false, "timezone": "UTC", "enforced": true}, w)
	accrued, ok := st["window_accrued"].(map[string]any)
	require.True(t, ok, "status --json has what accrued in the window: %v", st)
	assert.Positive(t, accrued["net_cost"], "100 GB stored since March")
	assert.Contains(t, accrued, "list_cost")
	assert.Contains(t, accrued, "savings")

	text := runBudgetSetCmd(t, "status", "p1")
	t.Log(text)
	assert.Contains(t, text, "Window: "+lifetime+": $")
	assert.Contains(t, text, " accrued so far\n")
	assert.NotContains(t, text, "not enforced")
	assert.Contains(t, runBudgetSetCmd(t, "list"), "Window:         "+lifetime+"\n")

	var g map[string]any
	require.NoError(t, json.Unmarshal([]byte(runBudgetSetCmd(t, "status", "--global", "--json")), &g))
	assert.Equal(t, map[string]any{"type": "lifetime", "start": "2026-03-04", "end_inclusive": false, "timezone": "UTC", "enforced": true}, g["window"])
	assert.Contains(t, runBudgetSetCmd(t, "status", "--global"),
		"Window: lifetime, since 2026-03-04 (UTC); `budget set --global --period monthly` to cap a month: $")

	after, err := os.ReadFile(store) //nolint:gosec // test-owned temp path
	require.NoError(t, err)
	assert.Equal(t, string(doc), string(after), "status and list write nothing")
	assert.NoFileExists(t, sibling, "status and list write nothing")

	runBudgetSetCmd(t, "set", "p1", "--cost", "2000")
	runBudgetSetCmd(t, "set", "--global", "--volume", "60")
	assertPeriod(t, "", storedProjectPeriod(t, store, "p1"), "a limits update writes no period")
	assert.NoFileExists(t, sibling, "nor a global_period")
}

// TestBudgetStatus_ShowsTheWindow: a monthly budget's status gives the
// month and what accrued in it; its JSON has the window, with enforced true
// (#1475), beside the cumulative figures.
func TestBudgetStatus_ShowsTheWindow(t *testing.T) {
	windowStore(t)
	before := time.Now()
	runBudgetSetCmd(t, "set", "p2", "--cost", "100")
	var st map[string]any
	require.NoError(t, json.Unmarshal([]byte(runBudgetSetCmd(t, "status", "p2", "--json")), &st))
	assert.Equal(t, "cumulative", st["period_type"])
	w, ok := st["window"].(map[string]any)
	require.True(t, ok, "status --json has the window: %v", st)
	month := strings.Split(thisMonth(time.Now()), " to ")
	if thisMonth(before) != thisMonth(time.Now()) && w["start"] != month[0] {
		month = strings.Split(thisMonth(before), " to ")
	}
	assert.Equal(t, map[string]any{"type": "monthly", "start": month[0], "end": month[1], "end_inclusive": true, "timezone": "UTC", "enforced": true}, w)
	assert.Equal(t, map[string]any{"list_cost": 0.0, "net_cost": 0.0, "savings": 0.0}, st["window_accrued"])

	text := runBudgetSetCmd(t, "status", "p2")
	assert.Contains(t, text, "Window: calendar month, "+month[0]+" to "+month[1]+" (UTC): $0.00 accrued so far\n")
	assert.Contains(t, runBudgetSetCmd(t, "list"), "Window:         calendar month, "+month[0]+" to "+month[1]+" (UTC)\n")
}

// TestBudgetSet_GlobalWindowOnALedgerItCantUse is #1474's delta 5 when the
// accrual ledger can't be used: an explicit --period exits 1 before anything
// is written, and a new global budget without one is saved, its window
// unknown until the ledger can be read, which errs high.
func TestBudgetSet_GlobalWindowOnALedgerItCantUse(t *testing.T) {
	const corrupt = "{not json"
	t.Run("explicit period", func(t *testing.T) {
		store, sibling := windowStore(t)
		require.NoError(t, os.WriteFile(sibling, []byte(corrupt), 0o600))
		err := runForError(t, "budget", "set", "--global", "--cost", "100", "--period", "quarterly")
		require.Error(t, err)
		t.Log(err)
		assert.Equal(t, ExitError, ExitCode(err), "exit 1: %v", err)
		assert.Contains(t, err.Error(), "the global budget's window is kept in the accrual ledger, which can't be written now, so nothing was saved")
		assert.NoFileExists(t, store, "nothing is written")
		data, rerr := os.ReadFile(sibling) //nolint:gosec // test-owned temp path
		require.NoError(t, rerr)
		assert.Equal(t, corrupt, string(data), "the ledger is kept as found")
	})
	t.Run("new budget, no period", func(t *testing.T) {
		store, sibling := windowStore(t)
		require.NoError(t, os.WriteFile(sibling, []byte(corrupt), 0o600))
		out := runBudgetSetCmd(t, "set", "--global", "--cost", "100")
		t.Log(out)
		limits, _ := readStoreLimits(t, store, "")
		assert.Equal(t, 100.0, limits.cost, "the limits are saved")
		assert.Contains(t, out, "Window:           unknown: ")
		data, rerr := os.ReadFile(sibling) //nolint:gosec // test-owned temp path
		require.NoError(t, rerr)
		assert.Equal(t, corrupt, string(data), "the ledger is kept as found")
	})
}

// TestBudgetSet_GlobalWindowWriteFails is #1474's delta 5 when the window's
// write fails after the limits were saved: exit 1, what was saved, and the
// exact command that retries, with the same arguments (and --period monthly
// for a new budget's default). The accrual ledger's file is held locked by
// another process, which a save waits ten seconds for, so each case takes
// that long.
func TestBudgetSet_GlobalWindowWriteFails(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the store lock: not in -short")
	}
	for _, tc := range []struct {
		name  string
		args  []string
		retry string
	}{
		{"explicit", []string{"--period", "fixed", "--start", "2026-07-01", "--end", "2027-06-30", "--volume", "7"},
			"Retry with: cargoship budget set --global --period fixed --start 2026-07-01 --end 2027-06-30 --volume 7"},
		{"new budget", []string{"--cost", "100", "--volume-alert", "0.5"}, "Retry with: cargoship budget set --global --period monthly --cost 100 --volume-alert 0.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "with space")
			store := filepath.Join(dir, "budgets.json")
			require.NoError(t, os.MkdirAll(dir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "budgets.accrual.json.lock"), []byte("1\n"), 0o600))
			err := runForError(t, slices.Concat([]string{"budget", "set", "--global", "--store", store}, tc.args)...)
			require.Error(t, err)
			t.Log(err)
			assert.Equal(t, ExitError, ExitCode(err), "exit 1: %v", err)
			assert.Contains(t, err.Error(), "the global budget's limits were saved (")
			assert.Contains(t, err.Error(), "Until it is, the global budget's window is lifetime.")
			assert.Contains(t, err.Error(), tc.retry+" --store '"+store+"'")
			_, state := readStoreLimits(t, store, "")
			assert.NotNil(t, state.GlobalBudget, "the limits were saved first")
			assert.Empty(t, storedGlobalPeriod(t, filepath.Join(dir, "budgets.accrual.json")), "the window wasn't")
		})
	}
}

// TestProjectMonthHint: the command status names to cap a project's budget
// to a month puts the project ID after "--", quoted for a shell, so an ID
// that starts with "-" isn't read as a flag (#1987 review, round 3).
func TestProjectMonthHint(t *testing.T) {
	for _, tc := range []struct{ project, want string }{
		{"p1", "budget set --period monthly -- p1"},
		{"-x", "budget set --period monthly -- -x"},
		{"it's", onPlatform(`budget set --period monthly -- 'it'\''s'`, `budget set --period monthly -- 'it''s'`)},
		{"=p", onPlatform("budget set --period monthly -- '=p'", "budget set --period monthly -- =p")},
	} {
		t.Run(tc.project, func(t *testing.T) {
			assert.Equal(t, tc.want, projectMonthHint(tc.project))
		})
	}
}
