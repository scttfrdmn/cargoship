package cost

// Budget windows (#1474, #1444 §3.1): a budget's cost is counted over a
// window of time, the calendar month, quarter or year that holds now, a
// fixed span of days, or the budget's lifetime. A window is a query over the
// accrual ledger, not stored state: only the period is stored, as a
// project's budget_period, or as the accrual ledger's global_period for the
// global budget (R2: no new budget meaning in a legacy object). Every bound
// is a UTC midnight (P10).
//
// Nothing enforces a window yet (WindowsEnforced): until #1475, every limit
// is checked on the legacy ledger, cumulative, as before.

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// WindowsEnforced reports whether the gates enforce a budget's window. Until
// #1475 they don't: every limit is checked on the recorded spend since the
// project's first record, as before, and status and `budget set` say so.
// #1475 flips it with the gate, so no build between says a window is
// enforced.
const WindowsEnforced = false

// WindowType names a budget window.
type WindowType string

// The budget windows.
const (
	// WindowMonthly is the calendar month that holds now: a new budget's
	// window (P2).
	WindowMonthly WindowType = "monthly"
	// WindowQuarterly is the calendar quarter that holds now: January, April,
	// July or October to the end of the third month.
	WindowQuarterly WindowType = "quarterly"
	// WindowYearly is the calendar year that holds now.
	WindowYearly WindowType = "yearly"
	// WindowFixed is a fixed span of days, such as a grant's period.
	WindowFixed WindowType = "fixed"
	// WindowLifetime is everything recorded, open-ended: what a budget with
	// no period, every budget set before windows, counts (P3, P4).
	WindowLifetime WindowType = "lifetime"
	// WindowUnknown is the global budget's window when the accrual ledger,
	// which holds it (global_period), can't be read; a status gives why
	// (BudgetWindowStatus.Unavailable).
	WindowUnknown WindowType = "unknown"
)

// Window is a budget's window at a time: its cost is what accrued in
// [Start, End), both UTC midnights. A lifetime window has neither, and
// counts everything.
type Window struct {
	Type       WindowType
	Start, End time.Time
}

// Last is the window's last day, its End's day before, inclusive; zero for a
// lifetime window.
func (w Window) Last() time.Time {
	if w.End.IsZero() {
		return time.Time{}
	}
	return w.End.AddDate(0, 0, -1)
}

// WindowSpec is a window as `budget set --period` names it: its type and,
// for a fixed window, its first and last days, UTC midnights, both counted.
type WindowSpec struct {
	Type        WindowType
	First, Last time.Time
}

// The `budget set --period` values, as ParseWindowSpec takes them.
const windowPeriods = "monthly, quarterly, yearly (or annual), fixed (with --start and --end) or lifetime"

// ParseWindowSpec parses `budget set`'s --period, --start and --end, each
// empty when not passed. It returns nil when none was, so the budget keeps
// its window. The CLI's usage errors (#1474): an unknown period; one this
// build doesn't support (daily, weekly, fiscal_year, grant, or custom, the
// stored name of fixed; P12); --start or --end without fixed; fixed without
// both; a date that isn't YYYY-MM-DD; and a start that isn't before the end.
func ParseWindowSpec(period, start, end string) (*WindowSpec, error) {
	if period == "" && start == "" && end == "" {
		return nil, nil
	}
	t := WindowType(strings.ToLower(strings.TrimSpace(period)))
	switch t {
	case "annual":
		t = WindowYearly
	case WindowMonthly, WindowQuarterly, WindowYearly, WindowFixed, WindowLifetime:
	case "":
		return nil, errors.New("--start and --end set a fixed window: pass --period fixed with them")
	case WindowType(config.BudgetPeriodCustom):
		return nil, errors.New("--period custom is how a fixed window is stored; use --period fixed --start YYYY-MM-DD --end YYYY-MM-DD")
	case WindowType(config.BudgetPeriodDaily), WindowType(config.BudgetPeriodWeekly), WindowType(config.BudgetPeriodFiscalYear),
		WindowType(config.BudgetPeriodGrant):
		return nil, fmt.Errorf("--period %s is not supported yet; use %s", t, windowPeriods)
	default:
		return nil, fmt.Errorf("--period %q is not a budget window; use %s", period, windowPeriods)
	}
	s := &WindowSpec{Type: t}
	if t != WindowFixed {
		if start != "" || end != "" {
			return nil, fmt.Errorf("--start and --end apply only to --period fixed, not --period %s", t)
		}
		return s, nil
	}
	if start == "" || end == "" {
		return nil, errors.New("--period fixed needs both --start and --end (YYYY-MM-DD, UTC)")
	}
	var err error
	for _, d := range []struct {
		flag, value string
		to          *time.Time
	}{{"--start", start, &s.First}, {"--end", end, &s.Last}} {
		if *d.to, err = time.Parse(time.DateOnly, d.value); err != nil {
			return nil, fmt.Errorf("%s %q is not a date (YYYY-MM-DD, UTC)", d.flag, d.value)
		}
	}
	if !s.First.Before(s.Last) {
		return nil, fmt.Errorf("--start %s must be before --end %s", start, end)
	}
	return s, nil
}

// String names s as `budget set --period` takes it: "monthly", or "fixed
// 2026-07-01 to 2027-06-30" for a fixed window.
func (s WindowSpec) String() string {
	if s.Type == WindowFixed {
		return fmt.Sprintf("fixed %s to %s", s.First.Format(time.DateOnly), s.Last.Format(time.DateOnly))
	}
	return string(s.Type)
}

// Args is s as `budget set` flags: --period, and --start and --end for a
// fixed window.
func (s WindowSpec) Args() []string {
	if s.Type == WindowFixed {
		return []string{"--period", string(WindowFixed), "--start", s.First.Format(time.DateOnly), "--end", s.Last.Format(time.DateOnly)}
	}
	return []string{"--period", string(s.Type)}
}

// budgetPeriod is s as a budget's stored period: nil for a lifetime window,
// which is a budget with no period. A fixed window is stored as custom, with
// its first and last days at 00:00 UTC. It is written with a max_budget and
// alert_threshold of 0, so a release before windows, which reads a project's
// period only for its grant name and its alert threshold's fallback
// (projectBudgetStatusAt), sees nothing new.
func (s WindowSpec) budgetPeriod() *config.BudgetPeriod {
	switch s.Type {
	case WindowLifetime:
		return nil
	case WindowFixed:
		first, last := s.First.UTC(), s.Last.UTC()
		return &config.BudgetPeriod{Type: config.BudgetPeriodCustom, StartDate: &first, EndDate: &last}
	}
	return &config.BudgetPeriod{Type: config.BudgetPeriodType(s.Type)}
}

// replacing is s as the period that replaces old, a project's stored one:
// old's grant name and alert threshold are kept, which a project's status
// reads (projectBudgetStatusAt), so a window's change changes neither. A
// lifetime window is no period, and keeps neither.
func (s WindowSpec) replacing(old *config.BudgetPeriod) *config.BudgetPeriod {
	p := s.budgetPeriod()
	if p != nil && old != nil {
		p.GrantName, p.AlertThreshold = old.GrantName, old.AlertThreshold
	}
	return p
}

// clonePeriod is a copy of p that shares nothing with it; nil for nil.
func clonePeriod(p *config.BudgetPeriod) *config.BudgetPeriod {
	if p == nil {
		return nil
	}
	c := *p
	for _, d := range []**time.Time{&c.StartDate, &c.EndDate} {
		if *d != nil {
			t := **d
			*d = &t
		}
	}
	return &c
}

// monthlyPeriod is a new budget's period (P2).
func monthlyPeriod() *config.BudgetPeriod {
	return WindowSpec{Type: WindowMonthly}.budgetPeriod()
}

// WindowOf is the window p sets at t, and "" or, for a period this build
// doesn't support, why. nil is a lifetime window. A period it doesn't
// support (daily, weekly, fiscal_year, grant, a rollover, a custom one
// without both dates, or an unknown type: a hand edit, a library caller, or
// a newer cargoship's) counts as lifetime, which counts everything, so it
// errs high (#1474's delta 4); it is kept as found.
func WindowOf(p *config.BudgetPeriod, t time.Time) (Window, string) {
	if p == nil {
		return Window{Type: WindowLifetime}, ""
	}
	t = t.UTC()
	month := func(y int, m time.Month) time.Time { return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC) }
	if p.EnableRollover {
		return Window{Type: WindowLifetime}, fmt.Sprintf("a %s period with rollover isn't supported yet, so it counts as lifetime", p.Type)
	}
	switch p.Type {
	case config.BudgetPeriodMonthly:
		s := month(t.Year(), t.Month())
		return Window{Type: WindowMonthly, Start: s, End: s.AddDate(0, 1, 0)}, ""
	case config.BudgetPeriodQuarterly:
		s := month(t.Year(), (t.Month()-1)/3*3+1)
		return Window{Type: WindowQuarterly, Start: s, End: s.AddDate(0, 3, 0)}, ""
	case config.BudgetPeriodYearly:
		s := month(t.Year(), time.January)
		return Window{Type: WindowYearly, Start: s, End: s.AddDate(1, 0, 0)}, ""
	case config.BudgetPeriodCustom:
		if p.StartDate == nil || p.EndDate == nil {
			return Window{Type: WindowLifetime}, "a custom period without both its start_date and end_date isn't supported, so it counts as lifetime"
		}
		first, last := utcDay(*p.StartDate), utcDay(*p.EndDate)
		if last.Before(first) {
			return Window{Type: WindowLifetime}, "a custom period that ends before it starts isn't supported, so it counts as lifetime"
		}
		return Window{Type: WindowFixed, Start: first, End: last.AddDate(0, 0, 1)}, ""
	}
	return Window{Type: WindowLifetime}, fmt.Sprintf("a %q period isn't supported yet, so it counts as lifetime", p.Type)
}

// utcDay is t's UTC day, at its midnight.
func utcDay(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// accruedIn is what l accrued in w by now, for project, or for every
// project when global: from w's start, or from the first accrual for a
// lifetime window, to now or w's end, whichever is earlier. A window that
// hasn't started has accrued nothing, and one that has ended its final
// total.
func (l AccrualLedger) accruedIn(w Window, project string, global bool, now time.Time) pricelist.Amount {
	to := now
	if !w.End.IsZero() && w.End.Before(to) {
		to = w.End
	}
	if !w.Start.IsZero() && !to.After(w.Start) {
		return pricelist.Amount{}
	}
	if global {
		return l.TotalCost(w.Start, to).Total()
	}
	return l.ProjectCost(project, w.Start, to).Total()
}

// firstDay is the UTC day of the first accrual l holds for project, or for
// every project when global: its earliest entry's start or digest day. Zero
// when it holds none.
func (l AccrualLedger) firstDay(project string, global bool) time.Time {
	var first time.Time
	earlier := func(t time.Time) {
		if first.IsZero() || t.Before(first) {
			first = t
		}
	}
	for _, e := range l.Entries {
		if global || e.Project == project {
			earlier(utcDay(e.Start))
		}
	}
	for p, d := range l.Digests {
		if !global && p != project {
			continue
		}
		for k := range d.Days {
			if day, err := time.Parse(time.DateOnly, k); err == nil {
				earlier(day)
			}
		}
	}
	return first
}

// BudgetWindowStatus is a budget's window in its status (#1474).
type BudgetWindowStatus struct {
	// Type is monthly, quarterly, yearly, fixed or lifetime; unknown for
	// the global budget when the accrual ledger can't be read.
	Type WindowType `json:"type"`
	// Start is the window's first day (YYYY-MM-DD, UTC); for a lifetime
	// window, the day of the first accrual, or "" before any.
	Start string `json:"start,omitempty"`
	// End is the window's last day, counted (EndInclusive); "" for a
	// lifetime window, which doesn't end.
	End          string `json:"end,omitempty"`
	EndInclusive bool   `json:"end_inclusive"`
	// Timezone is the bounds' time zone: always UTC (P10).
	Timezone string `json:"timezone"`
	// Enforced is whether the gates enforce the window (WindowsEnforced):
	// false until #1475, so the limits are checked on the recorded spend
	// since the first record, as before.
	Enforced bool `json:"enforced"`
	// Unsupported says why a stored period this build doesn't support counts
	// as lifetime; empty for one it supports.
	Unsupported string `json:"unsupported,omitempty"`
	// Unavailable says why the accrual ledger can't give the window's
	// accrued total (WindowAccrued is then absent); empty when it can.
	Unavailable string `json:"unavailable,omitempty"`
}

// windowStatus is w's status, with first the first accrual's day for a
// lifetime window, and unsupported why a stored period counts as lifetime.
func windowStatus(w Window, first time.Time, unsupported string) *BudgetWindowStatus {
	s := &BudgetWindowStatus{Type: w.Type, Timezone: "UTC", Enforced: WindowsEnforced, Unsupported: unsupported}
	switch w.Type {
	case WindowLifetime:
		if !first.IsZero() {
			s.Start = first.Format(time.DateOnly)
		}
	case WindowUnknown:
	default:
		s.Start, s.End, s.EndInclusive = w.Start.Format(time.DateOnly), w.Last().Format(time.DateOnly), true
	}
	return s
}
