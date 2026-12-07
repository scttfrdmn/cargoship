package cost

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// at is a UTC time.
func at(y int, m time.Month, d, h, mi, s int) time.Time {
	return time.Date(y, m, d, h, mi, s, 0, time.UTC)
}

// TestWindowOf_Boundaries pins #1474's windows in UTC: a window is
// [Start, End), both UTC midnights, so a second before a month, quarter or
// year ends is in it and its first second is in the next; February ends on
// the 28th or, in a leap year, the 29th; quarters start in January, April,
// July and October; and a time in another zone is taken in UTC.
func TestWindowOf_Boundaries(t *testing.T) {
	period := func(p config.BudgetPeriodType) *config.BudgetPeriod { return &config.BudgetPeriod{Type: p} }
	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	for _, tc := range []struct {
		name        string
		p           *config.BudgetPeriod
		t           time.Time
		start, last time.Time
	}{
		{"month's last second", period(config.BudgetPeriodMonthly), at(2026, 12, 31, 23, 59, 59), day(2026, 12, 1), day(2026, 12, 31)},
		{"month's first second", period(config.BudgetPeriodMonthly), at(2027, 1, 1, 0, 0, 0), day(2027, 1, 1), day(2027, 1, 31)},
		{"30-day month", period(config.BudgetPeriodMonthly), at(2026, 4, 30, 12, 0, 0), day(2026, 4, 1), day(2026, 4, 30)},
		{"February", period(config.BudgetPeriodMonthly), at(2027, 2, 15, 0, 0, 0), day(2027, 2, 1), day(2027, 2, 28)},
		{"leap February", period(config.BudgetPeriodMonthly), at(2028, 2, 29, 23, 59, 59), day(2028, 2, 1), day(2028, 2, 29)},
		{"after leap day", period(config.BudgetPeriodMonthly), at(2028, 3, 1, 0, 0, 0), day(2028, 3, 1), day(2028, 3, 31)},
		{"evening in New York is tomorrow in UTC", period(config.BudgetPeriodMonthly), time.Date(2026, 12, 31, 20, 0, 0, 0, newYork), day(2027, 1, 1), day(2027, 1, 31)},
		{"Q1's last second", period(config.BudgetPeriodQuarterly), at(2026, 3, 31, 23, 59, 59), day(2026, 1, 1), day(2026, 3, 31)},
		{"Q2 starts in April", period(config.BudgetPeriodQuarterly), at(2026, 4, 1, 0, 0, 0), day(2026, 4, 1), day(2026, 6, 30)},
		{"Q3 starts in July", period(config.BudgetPeriodQuarterly), at(2026, 7, 1, 0, 0, 0), day(2026, 7, 1), day(2026, 9, 30)},
		{"Q4 starts in October", period(config.BudgetPeriodQuarterly), at(2026, 10, 1, 0, 0, 0), day(2026, 10, 1), day(2026, 12, 31)},
		{"Q4's last second", period(config.BudgetPeriodQuarterly), at(2026, 12, 31, 23, 59, 59), day(2026, 10, 1), day(2026, 12, 31)},
		{"leap Q1", period(config.BudgetPeriodQuarterly), at(2028, 2, 29, 0, 0, 0), day(2028, 1, 1), day(2028, 3, 31)},
		{"year's last second", period(config.BudgetPeriodYearly), at(2028, 12, 31, 23, 59, 59), day(2028, 1, 1), day(2028, 12, 31)},
		{"year's first second", period(config.BudgetPeriodYearly), at(2029, 1, 1, 0, 0, 0), day(2029, 1, 1), day(2029, 12, 31)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, unsupported := WindowOf(tc.p, tc.t)
			assert.Empty(t, unsupported)
			assert.Equal(t, WindowType(tc.p.Type), w.Type)
			assert.Equal(t, tc.start, w.Start)
			assert.Equal(t, tc.last, w.Last())
			assert.Equal(t, tc.last.AddDate(0, 0, 1), w.End, "half-open: the end is the next window's start")
			assert.False(t, tc.t.Before(w.Start), "t is in its window")
			assert.True(t, tc.t.Before(w.End), "t is in its window")
		})
	}
}

// TestWindowOf_Fixed: a fixed window, stored as custom, is its days, both
// counted: [first 00:00, last+1 00:00) UTC, wherever t is, before, in or
// after it. Dates not at a UTC midnight are taken on their UTC day.
func TestWindowOf_Fixed(t *testing.T) {
	first, last := day(2026, 7, 1), day(2027, 6, 30)
	p := &config.BudgetPeriod{Type: config.BudgetPeriodCustom, StartDate: &first, EndDate: &last}
	for _, now := range []time.Time{at(2026, 6, 30, 23, 59, 59), at(2026, 12, 7, 0, 0, 0), at(2027, 7, 1, 0, 0, 0)} {
		w, unsupported := WindowOf(p, now)
		assert.Empty(t, unsupported)
		assert.Equal(t, Window{Type: WindowFixed, Start: first, End: day(2027, 7, 1)}, w, now.String())
		assert.Equal(t, last, w.Last())
	}
	offset := time.FixedZone("UTC+10", 10*3600)
	s, e := time.Date(2028, 2, 29, 9, 0, 0, 0, offset), time.Date(2028, 3, 1, 23, 0, 0, 0, offset)
	w, _ := WindowOf(&config.BudgetPeriod{Type: config.BudgetPeriodCustom, StartDate: &s, EndDate: &e}, time.Now())
	assert.Equal(t, Window{Type: WindowFixed, Start: day(2028, 2, 28), End: day(2028, 3, 2)}, w, "each date's UTC day")
}

// TestWindowOf_Unsupported is #1474's delta 4: a period this build doesn't
// support counts as lifetime, which counts everything and so errs high, and
// says why; none is lifetime with nothing to say.
func TestWindowOf_Unsupported(t *testing.T) {
	first, last := day(2026, 7, 1), day(2027, 6, 30)
	for _, tc := range []struct {
		name string
		p    *config.BudgetPeriod
		why  string
	}{
		{"none", nil, ""},
		{"daily", &config.BudgetPeriod{Type: config.BudgetPeriodDaily}, `a "daily" period isn't supported yet, so it counts as lifetime`},
		{"weekly", &config.BudgetPeriod{Type: config.BudgetPeriodWeekly}, `a "weekly" period isn't supported yet`},
		{"fiscal year", &config.BudgetPeriod{Type: config.BudgetPeriodFiscalYear, FiscalYearStartMonth: 10}, `a "fiscal_year" period isn't supported yet`},
		{"grant", &config.BudgetPeriod{Type: config.BudgetPeriodGrant, StartDate: &first, EndDate: &last}, `a "grant" period isn't supported yet`},
		{"a newer build's", &config.BudgetPeriod{Type: "biweekly"}, `a "biweekly" period isn't supported yet`},
		{"rollover", &config.BudgetPeriod{Type: config.BudgetPeriodMonthly, EnableRollover: true}, "a monthly period with rollover isn't supported yet, so it counts as lifetime"},
		{"custom without an end", &config.BudgetPeriod{Type: config.BudgetPeriodCustom, StartDate: &first}, "a custom period without both its start_date and end_date isn't supported"},
		{"custom reversed", &config.BudgetPeriod{Type: config.BudgetPeriodCustom, StartDate: &last, EndDate: &first}, "a custom period that ends before it starts isn't supported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, why := WindowOf(tc.p, at(2026, 12, 7, 0, 0, 0))
			assert.Equal(t, Window{Type: WindowLifetime}, w)
			if tc.why == "" {
				assert.Empty(t, why)
			} else {
				assert.Contains(t, why, tc.why)
			}
		})
	}
}

// TestParseWindowSpec covers `budget set --period`'s parse (the CLI's tests
// pin its messages and exit code): a spec for each window, none when no flag
// is passed, and each refusal.
func TestParseWindowSpec(t *testing.T) {
	for _, tc := range []struct {
		period, start, end string
		want               *WindowSpec
		err                string
	}{
		{"", "", "", nil, ""},
		{"monthly", "", "", &WindowSpec{Type: WindowMonthly}, ""},
		{" Quarterly ", "", "", &WindowSpec{Type: WindowQuarterly}, ""},
		{"yearly", "", "", &WindowSpec{Type: WindowYearly}, ""},
		{"annual", "", "", &WindowSpec{Type: WindowYearly}, ""},
		{"lifetime", "", "", &WindowSpec{Type: WindowLifetime}, ""},
		{"fixed", "2028-02-29", "2028-03-01", &WindowSpec{Type: WindowFixed, First: day(2028, 2, 29), Last: day(2028, 3, 1)}, ""},
		{"fixed", "2029-02-29", "2029-03-01", nil, `--start "2029-02-29" is not a date`},
		{"fixed", "2026-07-01", "", nil, "--period fixed needs both"},
		{"fixed", "2026-07-02", "2026-07-01", nil, "--start 2026-07-02 is after --end 2026-07-01"},
		// #1857 review nit 2: --end is counted, so one day is a window.
		{"fixed", "2027-06-30", "2027-06-30", &WindowSpec{Type: WindowFixed, First: day(2027, 6, 30), Last: day(2027, 6, 30)}, ""},
		// Nit 6: a library caller's blank period is named.
		{" ", "", "", nil, `--period " " is empty; use monthly, quarterly`},
		{" ", "2026-07-01", "2026-07-02", nil, `--period " " is empty`},
		{"lifetime", "", "2026-07-01", nil, "--start and --end apply only to --period fixed, not --period lifetime"},
		{"", "2026-07-01", "", nil, "pass --period fixed with them"},
		{"custom", "2026-07-01", "2027-06-30", nil, "--period custom is how a fixed window is stored"},
		{"grant", "", "", nil, "--period grant is not supported yet"},
		{"monthy", "", "", nil, `--period "monthy" is not a budget window`},
	} {
		t.Run(tc.period+" "+tc.start+" "+tc.end, func(t *testing.T) {
			got, err := ParseWindowSpec(tc.period, tc.start, tc.end)
			if tc.err != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.err)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestWindowSpec_StoredPeriod pins the stored shape (the compat lane reads
// it as old binaries keep it): alert_threshold 0, max_budget 0 until
// UpdateProjectBudget writes the cost limit there
// (TestUpdateProjectBudget_PeriodCarriesTheCostLimit), a fixed window as
// custom with its days at 00:00 UTC, which WindowOf reads back as the same
// days, and lifetime as no period.
func TestWindowSpec_StoredPeriod(t *testing.T) {
	for _, tc := range []struct {
		spec WindowSpec
		json string
	}{
		{WindowSpec{Type: WindowMonthly}, `{"type":"monthly","max_budget":0,"alert_threshold":0}`},
		{WindowSpec{Type: WindowQuarterly}, `{"type":"quarterly","max_budget":0,"alert_threshold":0}`},
		{WindowSpec{Type: WindowYearly}, `{"type":"yearly","max_budget":0,"alert_threshold":0}`},
		{WindowSpec{Type: WindowFixed, First: day(2026, 7, 1), Last: day(2027, 6, 30)},
			`{"type":"custom","start_date":"2026-07-01T00:00:00Z","end_date":"2027-06-30T00:00:00Z","max_budget":0,"alert_threshold":0}`},
	} {
		t.Run(tc.spec.String(), func(t *testing.T) {
			p := tc.spec.budgetPeriod()
			data, err := json.Marshal(p)
			require.NoError(t, err)
			assert.JSONEq(t, tc.json, string(data))
			var back config.BudgetPeriod
			require.NoError(t, json.Unmarshal(data, &back))
			w, unsupported := WindowOf(&back, day(2026, 12, 7))
			assert.Empty(t, unsupported)
			assert.Equal(t, tc.spec.Type, w.Type)
			if tc.spec.Type == WindowFixed {
				assert.Equal(t, tc.spec.First, w.Start)
				assert.Equal(t, tc.spec.Last, w.Last())
			}
		})
	}
	assert.Nil(t, WindowSpec{Type: WindowLifetime}.budgetPeriod(), "lifetime is no period")
	assert.Equal(t, []string{"--period", "fixed", "--start", "2026-07-01", "--end", "2027-06-30"},
		WindowSpec{Type: WindowFixed, First: day(2026, 7, 1), Last: day(2027, 6, 30)}.Args())
	assert.Equal(t, []string{"--period", "monthly"}, WindowSpec{Type: WindowMonthly}.Args())
}

// TestWindowSpec_ReplacingKeepsTheGrant: a window's change keeps the
// replaced period's grant name and alert threshold, which a project's status
// reads; lifetime is no period at all.
func TestWindowSpec_ReplacingKeepsTheGrant(t *testing.T) {
	old := &config.BudgetPeriod{Type: config.BudgetPeriodGrant, GrantName: "NSF-123", AlertThreshold: 0.9, MaxBudget: 500}
	got := WindowSpec{Type: WindowQuarterly}.replacing(old)
	assert.Equal(t, &config.BudgetPeriod{Type: config.BudgetPeriodQuarterly, GrantName: "NSF-123", AlertThreshold: 0.9}, got)
	assert.Nil(t, WindowSpec{Type: WindowLifetime}.replacing(old))
	assert.Equal(t, monthlyPeriod(), WindowSpec{Type: WindowMonthly}.replacing(nil))
}

// TestWindowSpec_Drops is #1857's review nit 3: replacing a stored period
// with lifetime, which is no period, drops its grant name and alert
// threshold, which status reads, and Drops names them; any other window
// keeps both (replacing), and a period with neither drops nothing.
func TestWindowSpec_Drops(t *testing.T) {
	grant := &config.BudgetPeriod{Type: config.BudgetPeriodGrant, GrantName: "NSF-123", AlertThreshold: 0.9}
	lifetime := WindowSpec{Type: WindowLifetime}
	assert.Equal(t, []string{`grant_name "NSF-123"`, "alert_threshold 0.9"}, lifetime.Drops(grant))
	assert.Equal(t, []string{"alert_threshold 0.000001"}, lifetime.Drops(&config.BudgetPeriod{Type: config.BudgetPeriodMonthly, AlertThreshold: 0.000001}))
	assert.Nil(t, lifetime.Drops(monthlyPeriod()), "a period with neither")
	assert.Nil(t, lifetime.Drops(nil), "no period")
	assert.Nil(t, WindowSpec{Type: WindowQuarterly}.Drops(grant), "another window keeps both")
}

// TestWindowOf_OneDay: a stored one-day fixed window is that day (#1857
// review nit 2).
func TestWindowOf_OneDay(t *testing.T) {
	d := day(2027, 6, 30)
	w, unsupported := WindowOf(WindowSpec{Type: WindowFixed, First: d, Last: d}.budgetPeriod(), d.Add(12*time.Hour))
	assert.Empty(t, unsupported)
	assert.Equal(t, Window{Type: WindowFixed, Start: d, End: d.AddDate(0, 0, 1)}, w)
	assert.Equal(t, d, w.Last())
}

// TestAccrualLedger_AccruedIn: a window's accrued total is the ledger's cost
// from its start to now or its end, whichever is first (#1474): a window
// that hasn't started has accrued nothing, one that has ended its final
// total, and a lifetime window everything. The global total is every
// project's.
func TestAccrualLedger_AccruedIn(t *testing.T) {
	l := AccrualLedger{Entries: []AccrualEntry{
		testEntry("a1", "alpha", config.StorageClassStandard, 100*gib, 1, at(2026, 3, 4, 12, 0, 0)),
		testEntry("b1", "beta", config.StorageClassStandard, 50*gib, 1, at(2026, 9, 1, 0, 0, 0)),
	}}
	require.NoError(t, l.Validate())
	now := at(2026, 12, 7, 6, 0, 0)
	month, _ := WindowOf(monthlyPeriod(), now)
	first, last := day(2026, 7, 1), day(2026, 9, 30)
	ended, _ := WindowOf(&config.BudgetPeriod{Type: config.BudgetPeriodCustom, StartDate: &first, EndDate: &last}, now)
	future := Window{Type: WindowFixed, Start: day(2027, 1, 1), End: day(2027, 2, 1)}
	lifetime := Window{Type: WindowLifetime}

	assert.Equal(t, l.ProjectCost("alpha", day(2026, 12, 1), now).Total(), l.accruedIn(month, "alpha", false, now))
	assert.Positive(t, l.accruedIn(month, "alpha", false, now).NetCost)
	assert.Equal(t, l.ProjectCost("alpha", first, day(2026, 10, 1)).Total(), l.accruedIn(ended, "alpha", false, now), "an ended window's final total")
	assert.Equal(t, l.accruedIn(ended, "alpha", false, now), l.accruedIn(ended, "alpha", false, now.AddDate(1, 0, 0)), "and it stays so")
	assert.Zero(t, l.accruedIn(future, "alpha", false, now), "a window that hasn't started")
	assert.Equal(t, l.ProjectCost("alpha", time.Time{}, now).Total(), l.accruedIn(lifetime, "alpha", false, now))
	assert.Equal(t, l.TotalCost(day(2026, 12, 1), now).Total(), l.accruedIn(month, "", true, now))
	assert.InDelta(t, l.accruedIn(month, "alpha", false, now).NetCost+l.accruedIn(month, "beta", false, now).NetCost,
		l.accruedIn(month, "", true, now).NetCost, 1e-12, "the global total is every project's")

	assert.Equal(t, day(2026, 3, 4), l.firstDay("alpha", false))
	assert.Equal(t, day(2026, 9, 1), l.firstDay("beta", false))
	assert.Equal(t, day(2026, 3, 4), l.firstDay("", true))
	assert.True(t, l.firstDay("gamma", false).IsZero())
}
