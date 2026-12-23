package cmd

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// Budget windows in the budget commands (#1474): `budget set`'s --period,
// --start and --end, and the window each budget command prints. The budget
// gate enforces a cost budget on its window (#1475).

// windowFlags are `budget set`'s window flags.
type windowFlags struct {
	period, start, end string
}

// add registers the flags on cmd.
func (f *windowFlags) add(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.period, "period", "",
		"Budget window: monthly, quarterly, yearly (or annual), fixed (with --start and --end) or lifetime, in UTC; "+
			"unless passed, an existing budget keeps its own, and a new one gets monthly")
	cmd.Flags().StringVar(&f.start, "start", "", "First day of a --period fixed window (YYYY-MM-DD, UTC)")
	cmd.Flags().StringVar(&f.end, "end", "", "Last day of a --period fixed window, counted (YYYY-MM-DD, UTC)")
}

// spec is the window the flags ask for, nil for none; a usage error for one
// ParseWindowSpec refuses, or for a flag passed empty.
func (f *windowFlags) spec(cmd *cobra.Command) (*cost.WindowSpec, error) {
	for _, name := range []string{"period", "start", "end"} {
		if fl := cmd.Flags().Lookup(name); fl.Changed && strings.TrimSpace(fl.Value.String()) == "" {
			return nil, fmt.Errorf("%w: --%s needs a value", ErrUsage, name)
		}
	}
	s, err := cost.ParseWindowSpec(f.period, f.start, f.end)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUsage, err)
	}
	return s, nil
}

// windowDescription is w as `budget status` and `budget list` give it:
// "calendar month, 2026-12-01 to 2026-12-31 (UTC)", or for a lifetime
// window "lifetime, since 2026-03-04 (UTC); `hint` to cap a month", which
// every line about such a budget says (#1474's delta 3). hint is the
// command that sets a month.
func windowDescription(w *cost.BudgetWindowStatus, hint string) string {
	var s string
	switch w.Type {
	case cost.WindowMonthly:
		s = fmt.Sprintf("calendar month, %s to %s (UTC)", w.Start, w.End)
	case cost.WindowQuarterly:
		s = fmt.Sprintf("calendar quarter, %s to %s (UTC)", w.Start, w.End)
	case cost.WindowYearly:
		s = fmt.Sprintf("calendar year, %s to %s (UTC)", w.Start, w.End)
	case cost.WindowFixed:
		s = fmt.Sprintf("fixed, %s to %s inclusive (UTC)", w.Start, w.End)
	case cost.WindowLifetime:
		s = "lifetime, " + lifetimeSince(w) + "; `" + hint + "` to cap a month"
	case cost.WindowUnknown:
		s = "unknown"
	default:
		s = string(w.Type)
	}
	if w.Unsupported != "" {
		s += " (" + w.Unsupported + ")"
	}
	return s
}

// lifetimeSince is when a lifetime window starts: its first accrual's day.
func lifetimeSince(w *cost.BudgetWindowStatus) string {
	if w.Start == "" {
		return "nothing recorded yet"
	}
	return "since " + w.Start + " (UTC)"
}

// windowApplied is w as `budget set` prints the window it applied, with
// maxBudget the budget's cost limit (0 for none): "$50000.00 per calendar
// month (UTC); this month: 2026-12-01 to 2026-12-31", or "$50000.00 for
// 2026-07-01 to 2027-06-30 inclusive (UTC)" for a fixed window (P2).
func windowApplied(w *cost.BudgetWindowStatus, maxBudget float64, hint string) string {
	amount := "unlimited"
	if maxBudget > 0 {
		amount = fmt.Sprintf("$%.2f", maxBudget)
	}
	var s string
	switch w.Type {
	case cost.WindowMonthly:
		s = fmt.Sprintf("%s per calendar month (UTC); this month: %s to %s", amount, w.Start, w.End)
	case cost.WindowQuarterly:
		s = fmt.Sprintf("%s per calendar quarter (UTC); this quarter: %s to %s", amount, w.Start, w.End)
	case cost.WindowYearly:
		s = fmt.Sprintf("%s per calendar year (UTC); this year: %s to %s", amount, w.Start, w.End)
	case cost.WindowFixed:
		s = fmt.Sprintf("%s for %s to %s inclusive (UTC)", amount, w.Start, w.End)
	case cost.WindowLifetime:
		s = fmt.Sprintf("%s over its lifetime, %s; `%s` to cap a month", amount, lifetimeSince(w), hint)
	default:
		return windowDescription(w, hint) + windowUnavailable(w)
	}
	if w.Unsupported != "" {
		s += " (" + w.Unsupported + ")"
	}
	return s
}

// windowUnavailable is ": " and why the window's accrued total, or for the
// global budget the window itself, can't be given; "" when it can.
func windowUnavailable(w *cost.BudgetWindowStatus) string {
	if w.Unavailable == "" {
		return ""
	}
	return ": " + w.Unavailable
}

// windowAccrued is what a window accrued so far, as status gives it, or
// "accrued: unavailable" and why.
func windowAccrued(w *cost.BudgetWindowStatus, a *pricingpkg.Amount) string {
	if a == nil {
		return "accrued: unavailable (" + w.Unavailable + ")"
	}
	digits := 2
	if a.NetCost != 0 && math.Abs(a.NetCost) < 0.01 {
		digits = 4
	}
	v := newListNetView(contractConfigured(), digits, *a)
	// #2217: an accrual that rounds to $0.0000 isn't shown as one, which
	// reads as nothing accrued.
	if a.NetCost > 0 && a.NetCost < 0.00005 {
		return "< $0.0001" + v.note(*a) + " accrued so far"
	}
	return v.text(*a) + " accrued so far"
}

// windowStatusLine is `budget status`'s Window line.
func windowStatusLine(s *cost.BudgetStatus, hint string) string {
	line := "Window: " + windowDescription(s.Window, hint)
	if s.Window.Type == cost.WindowUnknown {
		return line + windowUnavailable(s.Window)
	}
	return line + ": " + windowAccrued(s.Window, s.WindowAccrued)
}

// printWindowApplied prints `budget set`'s Window line for s, the budget's
// status after the set.
func printWindowApplied(s *cost.BudgetStatus, hint string) {
	if s == nil || s.Window == nil {
		return
	}
	termsafe.Printf("   Window:           %s\n", windowApplied(s.Window, s.MaxBudget, hint))
}

// projectMonthHint is the command that caps project's budget to a month:
// the project ID after "--", since one may start with "-", which would read
// as a flag (#1987 review, round 3).
func projectMonthHint(project string) string {
	return "budget set --period monthly -- " + shellArg(project)
}

// globalMonthHint is the command that caps the global budget to a month.
const globalMonthHint = "budget set --global --period monthly"

// globalWindowFailure is the error of a `budget set --global` whose limits
// were saved but whose window wasn't (#1474's delta 5): what was saved, the
// window the budget has meanwhile (now, nil when unknown), and the exact
// command that retries, with the same arguments, and --period added when
// the window was a new budget's default.
func globalWindowFailure(cmd *cobra.Command, e *cost.GlobalWindowError, now *cost.BudgetWindowStatus) error {
	args := []string{"cargoship", "budget", "set", "--global"}
	if !cmd.Flags().Changed("period") {
		args = append(args, e.Window.Args()...)
	}
	for _, name := range []string{"period", "start", "end", "cost", "volume", "cost-alert", "volume-alert", "store"} {
		if f := cmd.Flags().Lookup(name); f != nil && f.Changed {
			args = append(args, "--"+name, flagArg(cmd, f))
		}
	}
	for i := 4; i < len(args); i++ {
		args[i] = shellArg(args[i])
	}
	meanwhile := "unknown"
	switch {
	case now == nil:
	case now.Type == cost.WindowLifetime && now.Unsupported == "":
		meanwhile = "lifetime"
	default:
		meanwhile = windowDescription(now, globalMonthHint)
	}
	return fmt.Errorf("the global budget's limits were saved (%s), but its window, %s, wasn't: %w. "+
		"Until it is, the global budget's window is %s. Retry with: %s",
		limitsSummary(e.Budget.MaxBudget, e.Budget.MaxVolumeGB), e.Window, e.Err, meanwhile, strings.Join(args, " "))
}

// flagArg is f's value, cmd's, as a command line gives it: a number in
// decimal, never in exponent notation (#1857 review nit 1: pflag prints
// --cost 1000000 as 1e+06).
func flagArg(cmd *cobra.Command, f *pflag.Flag) string {
	if f.Value.Type() == "float64" {
		if v, err := cmd.Flags().GetFloat64(f.Name); err == nil {
			return strconv.FormatFloat(v, 'f', -1, 64)
		}
	}
	return f.Value.String()
}

// limitsSummary is a budget's cost and volume limits, as an error names
// them.
func limitsSummary(maxBudget, maxVolumeGB float64) string {
	c, v := "unlimited cost", "unlimited volume"
	if maxBudget > 0 {
		c = fmt.Sprintf("cost $%.2f", maxBudget)
	}
	if maxVolumeGB > 0 {
		v = fmt.Sprintf("volume %.2f GB", maxVolumeGB)
	}
	return c + ", " + v
}

// globalSetError is the error of a `budget set --global` that failed, m's.
func globalSetError(cmd *cobra.Command, m *cost.Manager, err error) error {
	var we *cost.GlobalWindowError
	if errors.As(err, &we) {
		return globalWindowFailure(cmd, we, m.GetGlobalTeamBudgetStatus().Window)
	}
	return fmt.Errorf("failed to set global budget: %w", err)
}

// shellArg is s quoted, when it needs it, for the shell of the platform
// CargoShip runs on: POSIX on Unix, PowerShell on Windows (#2046). So a
// command a message names can be pasted as it is (shellarg.Quote, which the
// budget gate's refusals use too).
func shellArg(s string) string {
	return shellarg.Quote(s)
}
