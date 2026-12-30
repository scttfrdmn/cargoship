package cost

// The budget gate (#1475, #1444 §3.2): an upload is refused when the
// projected total of a cost budget's window would be over the budget with
// it (ProjectWindow), for the project's budget, in its window
// (budget_period), and for the global budget, in the accrual ledger's
// global window, over every project. Budgets are enforced on net.
//
// A cost budget is enforced on the accrual ledger, so a ledger this build
// can't use refuses while one applies (the fail-closed contract of #1768):
// one the store denied, one a newer cargoship wrote, one that can't be
// parsed, and one read from the local mirror, which may be stale. So do
// budgets read from the S3 store's local mirror (#1987 review I2). With no
// cost limit nothing is enforced on it, and the volume quota is the
// records', as before (#1702, P6).

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// NewUploadOf is the upload a projection gates, priced in class as est,
// EstimateOperationCost's estimate of it there, prices it: at the rate the
// entry its record makes accrues at (recordedEntry). bytes is the size its
// storage is priced on (NewUpload.Bytes): the raw bytes, with the caller's
// allowance for the archive's own overhead (#1970), since what S3 will
// store isn't known before the upload. The entry then accrues on what S3
// stores (AccrualEntry.PricedBytes, #1702), so the projection errs high, by
// the allowance and by what the data compresses. It refuses what
// ProjectWindow would.
func NewUploadOf(class config.StorageClass, bytes int64, est *CostEstimate) (NewUpload, error) {
	if est == nil {
		return NewUpload{}, errors.New("no estimate to price the upload from")
	}
	u := NewUpload{Class: class, Bytes: bytes, Objects: est.knownObjects(), Rate: est.accrualRate(class), OneTime: est.RequestCostListNet}
	at := est.EstimatedAt
	if at.IsZero() {
		at = time.Now()
	}
	if _, err := u.entry(at.UTC()); err != nil {
		return NewUpload{}, fmt.Errorf("price the upload in %s: %w", class, err)
	}
	return u, nil
}

// CheckWindowBudgets is the budget gate (#1475): it refuses loads, the
// uploads an operation makes, for projectID, when the projected total of
// the project's cost budget's window, or of the global budget's, would be
// over the budget with them, as a *BudgetExceededError. Each load is the
// upload in each class it can land in (#1443), and is priced at the one
// whose cost in the window is the most. With no load, it refuses when the
// window's total is over the budget without one.
//
// It refuses, too, with a *BudgetWindowEndedError when a fixed window has
// ended, so no window counts the uploads; and with a
// *BudgetUnenforceableError when a cost budget applies and the accrual
// ledger can't be used, or the budgets were read from the S3 store's local
// mirror (BudgetsFromMirror). A fixed window that hasn't started is
// projected from its start, erring high: an upload's requests are counted
// in it.
//
// It checks the cost budgets set in the budget store: a library's
// BudgetPeriods and MaxMonthlyBudget are checked by CheckProjectBudget,
// which the CLI doesn't use. The store is the one this Manager last read:
// Reload re-reads it.
func (m *Manager) CheckWindowBudgets(projectID string, loads ...[]NewUpload) error {
	return m.checkWindowBudgets(projectID, nil, loads)
}

// checkWindowBudgets is CheckWindowBudgets with reserved, the live
// reservations of other gates (#2880), counted in each budget they fall
// in: a project's budget counts its project's, and the global budget every
// project's.
func (m *Manager) checkWindowBudgets(projectID string, reserved []budgetReservation, loads [][]NewUpload) error {
	project, global := m.windowBudgets(projectID)
	if !project && !global {
		return nil
	}
	if m.fromMirror != nil {
		return &BudgetUnenforceableError{Err: m.fromMirror}
	}
	pb, gb := m.config.ProjectBudgets[projectID], m.config.GlobalBudget
	b := m.accrualBook()
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.unusableLocked(); err != nil {
		return &BudgetUnenforceableError{Err: err}
	}
	now := b.storeNowLocked()
	if project {
		w, unsupported := WindowOf(pb.BudgetPeriod, now)
		g := windowGate{project: projectID, window: w, unsupported: unsupported, budget: pb.MaxBudget, currency: m.config.Pricing.Currency}
		if err := g.check(b.view, now, loads, reservedIn(reserved, projectID, false)); err != nil {
			return err
		}
	}
	if global {
		w, unsupported := WindowOf(b.view.GlobalPeriod, now)
		g := windowGate{global: true, window: w, unsupported: unsupported, budget: gb.MaxBudget, currency: m.config.Pricing.Currency}
		return g.check(b.view, now, loads, reservedIn(reserved, projectID, true))
	}
	return nil
}

// WindowBudgetsApply reports whether CheckWindowBudgets checks a cost
// budget for projectID: the project's or the global one, with a limit.
func (m *Manager) WindowBudgetsApply(projectID string) bool {
	project, global := m.windowBudgets(projectID)
	return project || global
}

// windowBudgets is whether projectID's cost budget, and the global one,
// have a limit for CheckWindowBudgets to check.
func (m *Manager) windowBudgets(projectID string) (project, global bool) {
	pb, ok := m.config.ProjectBudgets[projectID]
	gb := m.config.GlobalBudget
	return projectID != "" && ok && limitSet(pb.MaxBudget), gb != nil && limitSet(gb.MaxBudget) // a NaN fails closed (#3078 review)
}

// windowGate is one cost budget the gate checks: project's, or the global
// one, in its window at the time of the check.
type windowGate struct {
	project     string
	global      bool
	window      Window
	unsupported string
	budget      float64
	currency    string
}

// check refuses loads, as CheckWindowBudgets does, against g in l at now,
// with reserved, the reservations other gates hold in g's scope, counted
// too (#2880), each load at its dearest class in the window, as loads are.
func (g windowGate) check(l AccrualLedger, now time.Time, loads [][]NewUpload, reserved []budgetReservation) error {
	w := g.window
	if !w.End.IsZero() && !now.Before(w.End) {
		return &BudgetWindowEndedError{ProjectID: g.project, Window: w}
	}
	at := now
	if !w.Start.IsZero() && at.Before(w.Start) {
		at = w.Start // (d): projected from its start
	}
	end, err := projectionEnd(w, at)
	if err != nil {
		return fmt.Errorf("budget gate: %w", err)
	}
	dearest := func(loads [][]NewUpload, what string) ([]NewUpload, []projectedUpload, error) {
		uploads := make([]NewUpload, 0, len(loads))
		projected := make([]projectedUpload, 0, len(loads))
		for _, alts := range loads {
			var pick *NewUpload
			var picked projectedUpload
			for i, u := range alts {
				n, err := u.projected(w, at, end)
				if err != nil {
					return nil, nil, fmt.Errorf("budget gate: %s: %w", what, err)
				}
				if pick == nil || n.cost.Total().NetCost > picked.cost.Total().NetCost {
					pick, picked = &alts[i], n
				}
			}
			if pick != nil {
				uploads, projected = append(uploads, *pick), append(projected, picked)
			}
		}
		return uploads, projected, nil
	}
	uploads, _, err := dearest(loads, "the upload")
	if err != nil {
		return err
	}
	p, err := l.ProjectWindow(w, g.project, g.global, at, uploads...)
	if err != nil {
		return fmt.Errorf("budget gate: %w", err)
	}
	for _, r := range reserved {
		_, held, err := dearest(r.counted, "an upload another gate reserved")
		if err != nil {
			return err
		}
		for _, n := range held {
			p.Reserved = p.Reserved.Plus(n.cost.Storage).Plus(n.cost.Requests)
		}
		p.ReservedUploads++
		if r.high {
			p.ReservedHigh++
		}
		if !r.Left.IsZero() || r.stopped {
			p.ReservedLeft = append(p.ReservedLeft, gateReservationOf(r))
		}
		if !r.beyond.IsZero() {
			p.ReservedBeyond = append(p.ReservedBeyond, gateReservationOf(r)) // #3002
		}
	}
	total := p.Total()
	if !overLimit(total.NetCost, g.budget) { // #3066: over by more than its rounding
		return nil
	}
	e := &BudgetExceededError{
		ProjectID: g.project, BudgetType: "project", MaxBudget: g.budget,
		CurrentSpend: p.WithoutUpload().Plus(p.Reserved).NetCost, AdditionalCost: p.New.Plus(p.NewOneTime).NetCost,
		ProjectedSpend: total.NetCost, Overage: total.NetCost - g.budget, Currency: g.currency,
		Projection: &p, Unsupported: g.unsupported,
	}
	if g.global {
		e.BudgetType = "global"
	}
	if w.Type == WindowLifetime {
		e.Since = l.firstDay(g.project, g.global)
	}
	return e
}

// BudgetWindowEndedError is the gate's refusal of an upload after its
// budget's fixed window has ended (#1474's delta 7): no window counts what
// it costs. A new window, or a lifetime one, lets it through.
type BudgetWindowEndedError struct {
	// ProjectID is the project whose budget it is; "" for the global budget.
	ProjectID string
	// Window is the window that ended.
	Window Window
}

// Error names the window, when it ended, and both ways on, each command on
// its own line.
func (e *BudgetWindowEndedError) Error() string {
	kind, subject := "project budget", fmt.Sprintf("project %q's", e.ProjectID)
	if e.ProjectID == "" {
		kind, subject = "global budget", "the global"
	}
	return fmt.Sprintf("%s: %s %s ended on %s, so no window counts this upload's cost, and it is refused. "+
		"Set a new window (monthly, quarterly, yearly, or fixed with --start and --end):\n  %s\nor count everything recorded:\n  %s",
		kind, subject, windowName(e.Window), e.Window.Last().Format(time.DateOnly),
		budgetSetCommand(e.ProjectID, "--period monthly"), budgetSetCommand(e.ProjectID, "--period lifetime"))
}

// budgetSetCommand is the command that sets flags on projectID's budget, or
// on the global one for "": the project ID quoted for a shell, after "--",
// since a project ID may start with "-", which would read as a flag (#1987
// review, round 3).
func budgetSetCommand(projectID, flags string) string {
	if projectID == "" {
		return "cargoship budget set --global " + flags
	}
	return "cargoship budget set " + flags + " -- " + shellarg.Quote(projectID)
}

// errBudgetsFromMirror is why a cost budget can't be enforced when the
// budgets were read from the S3 store's local mirror (#1987 review I2): the
// store's read was refused or failed, and the mirror may be stale, so a
// budget lowered or set since isn't in it.
var errBudgetsFromMirror = errors.New("the budgets were read from the budget store's local mirror, which may be stale")

// BudgetsFromMirrorError is why the budgets were read from an S3 store's
// local mirror (Manager.BudgetsFromMirror): S3 refused or failed the read.
// It matches errBudgetsFromMirror and Err.
type BudgetsFromMirrorError struct {
	// Store is the S3 store, s3://bucket/prefix/.
	Store string
	// Written is when the mirror was last written, so a budget set in the
	// store since isn't in it; zero when that can't be told.
	Written time.Time
	// Err is S3's error.
	Err error
}

// Error names the mirror, when it was last written, the store and S3's
// error.
func (e *BudgetsFromMirrorError) Error() string {
	written := ""
	if !e.Written.IsZero() {
		written = " (last written " + e.Written.UTC().Format("2006-01-02 15:04 UTC") + ")"
	}
	return fmt.Sprintf("%s%s, because S3 couldn't be read: %s: %v", errBudgetsFromMirror, written, e.Store, e.Err)
}

// Unwrap is errBudgetsFromMirror and S3's error.
func (e *BudgetsFromMirrorError) Unwrap() []error { return []error{errBudgetsFromMirror, e.Err} }

// Since is when a budget set in the store isn't in the mirror from, as a
// message names it: the time the mirror was last written, or "the mirror
// was last written" when that can't be told.
func (e *BudgetsFromMirrorError) Since() string {
	if e.Written.IsZero() {
		return "the mirror was last written"
	}
	return e.Written.UTC().Format("2006-01-02 15:04 UTC")
}

// BudgetUnenforceableError is the gate's refusal when a cost budget applies
// but the accrual ledger it is enforced on can't be used (#1768's contract
// for #1475): the store denied it, a newer cargoship wrote it, it can't be
// parsed, or only the local mirror, which may be stale, could be read. Or
// the budgets themselves were read from the local mirror (#1987 review I2),
// when a cost budget or, VolumeQuota, a volume quota applies (round 3, M1).
type BudgetUnenforceableError struct {
	// Err is why: the ledger's read or save error, or why the budgets were
	// read from the mirror.
	Err error
	// VolumeQuota is whether a volume quota, not a cost budget, is what
	// can't be enforced (CheckProjectVolumeQuota).
	VolumeQuota bool
}

// Error names the cause and what would let the budget be enforced.
func (e *BudgetUnenforceableError) Error() string {
	what, noun := "the cost budget", "a budget"
	if e.VolumeQuota {
		what, noun = "the volume quota", "a quota"
	}
	var lead, advice string
	var reservations *reservationsError
	switch {
	case errors.Is(e.Err, errAccrualAccessDenied):
		// The cause names the key, the action and the policy needed.
	case errors.As(e.Err, &reservations):
		// #2988: the reservations, not the ledger, which the gate checked
		// first: moving the ledger aside, as for one that is corrupt,
		// loses its records.
		// Round 2: and so for a read or a write of them that failed,
		// which was called the ledger's.
		switch reservations.kind {
		case reservationsEntry:
			lead = "one of the budget gate's reservations can't be counted, but the accrual ledger itself is fine: "
		case reservationsRead:
			lead = "the budget gate's reservations can't be read, but the accrual ledger itself is fine: "
		case reservationsWrite:
			lead = "the budget gate's reservation can't be written, but the accrual ledger itself is fine: "
		default:
			lead = "the budget gate's reservations can't be used, but the accrual ledger itself is fine: "
		}
		if errors.Is(e.Err, errAccrualNewerFormat) {
			advice = "; upgrade cargoship to read them"
		}
	case errors.Is(e.Err, errAccrualNewerFormat):
		advice = "; upgrade cargoship to read it"
	case errors.Is(e.Err, ErrBudgetStoreCorrupt):
		lead = "the accrual ledger is corrupt: "
	case errors.Is(e.Err, errAccrualFromMirror):
		advice = "; " + noun + " isn't enforced on a copy that may be stale, so retry once the store can be reached"
	case errors.Is(e.Err, errBudgetsFromMirror) && isAccessDenied(e.Err):
		advice = "; S3 denied the read: grant s3:ListBucket on the bucket and s3:GetObject on the store's objects"
	case errors.Is(e.Err, errBudgetsFromMirror):
		advice = "; " + noun + " isn't enforced on it, so retry once S3 can be read"
	default:
		lead = "the accrual ledger can't be used: "
	}
	return what + " can't be enforced: " + lead + e.Err.Error() + advice
}

// VolumeQuotasApply reports whether CheckProjectVolumeQuota checks a volume
// quota for projectID: the project's, the global one, or the active budget
// period's, with a limit.
func (m *Manager) VolumeQuotasApply(projectID string) bool {
	if pb, ok := m.config.ProjectBudgets[projectID]; ok && pb.MaxVolumeGB != 0 {
		return true
	}
	if gb := m.config.GlobalBudget; gb != nil && gb.MaxVolumeGB > 0 {
		return true
	}
	if periods := m.config.BudgetPeriods; len(periods) > 0 {
		i := m.config.ActiveBudgetPeriodIndex
		if i < 0 || i >= len(periods) {
			i = 0
		}
		return periods[i].MaxVolumeGB != 0
	}
	return false
}

// volumeQuotaFromMirror refuses a check of projectID's volume quotas, as a
// *BudgetUnenforceableError, when the budgets were read from the S3 store's
// local mirror and one applies (#1987 review, round 3, M1). The mirror's
// records are as stale as its budgets: another machine's uploads since aren't
// in them, so a quota checked on them failed open.
func (m *Manager) volumeQuotaFromMirror(projectID string) error {
	if m.fromMirror == nil || !m.VolumeQuotasApply(projectID) {
		return nil
	}
	return &BudgetUnenforceableError{Err: m.fromMirror, VolumeQuota: true}
}

// Unwrap is why.
func (e *BudgetUnenforceableError) Unwrap() error { return e.Err }

// windowName names w as a refusal does: "fixed window, 2026-07-01 to
// 2027-06-30 (UTC)", or, for a lifetime window, "budget has no window
// (lifetime)".
func windowName(w Window) string {
	if w.End.IsZero() {
		return "budget has no window (lifetime)"
	}
	return fmt.Sprintf("%s window, %s to %s (UTC)", w.Type, w.Start.Format(time.DateOnly), w.Last().Format(time.DateOnly))
}

// projectionText is a refusal on p, e's projection: the window, the total
// against the budget, and each term, in net, with list prices beside them
// when a contract saved anything.
func (e *BudgetExceededError) projectionText() string {
	p := e.Projection
	total := p.Total()
	withList := total.Savings != 0
	// #3021: the total, the overage and the budget at one precision, and
	// each term at least at it.
	at := amountsAt(total.NetCost, e.Overage, e.MaxBudget)
	money := func(a pricelist.Amount) string {
		s := at(a.NetCost) + " " + e.Currency
		if withList {
			s += " net (" + at(a.ListCost) + " list)"
		}
		return s
	}
	usd := func(v float64) string { return at(v) + " " + e.Currency }

	kind, subject := "project budget exceeded", fmt.Sprintf("project %q's", e.ProjectID)
	if e.ProjectID == "" {
		kind, subject = "global budget exceeded", "the global"
	}
	var b strings.Builder
	link := ","
	if p.Window.End.IsZero() {
		link = ", and"
	}
	fmt.Fprintf(&b, "%s: %s %s%s is projected at %s with this upload, %s over its budget of %s:\n",
		kind, subject, windowName(p.Window), link, money(total), usd(e.Overage), usd(e.MaxBudget))

	// to says where a term is projected to.
	to := func(end time.Time, minimum bool) string {
		switch {
		case !p.Window.End.IsZero():
			return "kept to the window's end (" + p.Window.Last().Format(time.DateOnly) + ")"
		case minimum:
			return "kept to " + end.Format("2006-01-02 15:04 UTC") + ", its minimum storage duration's end"
		}
		return "kept a month, to " + end.Format("2006-01-02 15:04 UTC")
	}
	existing := to(p.End, false)
	if p.ExistingEnd.After(p.End) {
		existing += ", or to its minimum storage duration's end where that is later, as late as " + p.ExistingEnd.Format("2006-01-02 15:04 UTC")
	}
	fmt.Fprintf(&b, "  accrued so far: %s\n", money(p.Accrued))
	fmt.Fprintf(&b, "  existing data, %s: %s, of which committed %s\n", existing, money(p.Existing), money(p.ExistingCommitted))
	fmt.Fprintf(&b, "  this upload, %s: %s, of which committed %s\n", to(p.NewEnd, p.NewEnd.After(p.End)), money(p.New), money(p.NewCommitted))
	fmt.Fprintf(&b, "  this upload's requests: %s", money(p.NewOneTime))
	if p.ReservedUploads > 0 {
		// #2880: what other gates let through and their records don't count
		// yet, at their dearest class in this window, storage and requests.
		uploads := "uploads in flight that other gates let through, reserved until their records count them"
		if p.ReservedUploads == 1 {
			uploads = "upload in flight that another gate let through, reserved until its record counts it"
		}
		fmt.Fprintf(&b, "\n  %d %s: %s", p.ReservedUploads, uploads, money(p.Reserved))
		if p.ReservedHigh > 0 {
			fmt.Fprintf(&b, "\n    %d of them counted high: in a storage class this cargoship doesn't price, or without its prices, "+
				"at the highest storage price and the longest minimum storage duration it knows", p.ReservedHigh)
		}
		for _, r := range p.ReservedLeft {
			if r.DatedBeyondGivesWaysOn() {
				continue // #3058 review, round 5: its DatedBeyondText, below, gives its ways on
			}
			fmt.Fprintf(&b, "\n    %s", leftReservationText(r))
		}
		for _, r := range p.ReservedBeyond {
			fmt.Fprintf(&b, "\n    %s", DatedBeyondText(r)) // #3002
		}
	}

	// #3066: over as the gate judges it, overLimit.
	if without := p.WithoutUpload(); overLimit(without.NetCost, e.MaxBudget) {
		by := "by the window's end (" + p.Window.Last().Format(time.DateOnly) + ")"
		if p.Window.End.IsZero() {
			by = "by " + latest(p.End, p.ExistingEnd).Format("2006-01-02 15:04 UTC")
		}
		raise := "raise the budget:\n  " + budgetSetCommand(e.ProjectID, "--cost USD")
		remedy := "delete data past its minimum storage duration, or " + raise
		switch p.Window.Type {
		case WindowMonthly, WindowQuarterly, WindowYearly:
			remedy = "delete data past its minimum storage duration, wait for the next window, from " + p.Window.End.Format(time.DateOnly) + ", or " + raise
		}
		fmt.Fprintf(&b, "\nexisting data alone reaches %s %s, so every upload is refused, however small: %s", money(without), by, remedy)
	} else if held := without.Plus(p.Reserved); p.ReservedUploads > 0 && overLimit(held.NetCost, e.MaxBudget) {
		fmt.Fprintf(&b, "\nexisting data and the uploads in flight reach %s, so every upload is refused until one of them ends and its record counts "+
			"what it stored, or its reservation expires; retry then. `cargoship budget status --global` shows each, with "+
			"until when it is counted", money(held))
	}
	if e.Unsupported != "" {
		fmt.Fprintf(&b, "\nits stored period isn't one this cargoship supports: %s", e.Unsupported)
	}
	if p.Window.End.IsZero() {
		since := "its first record"
		if !e.Since.IsZero() {
			since = e.Since.Format(time.DateOnly)
		}
		fmt.Fprintf(&b, "\nwith no window, a budget counts all the storage accrued since %s, and the data stored kept a month ahead or to its minimum storage duration's end, "+
			"whichever is later; before v0.52.0, only each upload's first month counted. "+
			"To count a window instead (monthly, quarterly, yearly, or fixed with --start and --end):\n  %s", since, budgetSetCommand(e.ProjectID, "--period monthly"))
	}
	return b.String()
}

// leftReservationText is what a refusal says of r, a reservation whose run
// left it (#2880 review), or stopped renewing it (StoppedReservationText,
// round 15): whose it is, when it expires, and the ways on. Its upload and
// host are another writer's, from the shared store, so each is shown as
// one line of a terminal can show it (termsafe.Line).
func leftReservationText(r GateReservation) string {
	if r.Stopped {
		return StoppedReservationText(r)
	}
	who := "a run"
	if r.Host != "" {
		who += " on " + termsafe.Line(r.Host)
	}
	left, until := r.Left.UTC().Format("2006-01-02 15:04 UTC"), r.CountedUntil().UTC().Format("2006-01-02 15:04 UTC")
	switch {
	case r.UploadID == "":
		return fmt.Sprintf("reservation %s was left at %s by %s that stored data no record counts, and is held until %s: "+
			"once that data is deleted or counted, `%s` removes it", termsafe.Line(r.ID), left, who, until, ReleaseCommand(r.ID))
	case !r.Completed.IsZero():
		// #3013: the dry run first, and what to check in it.
		return fmt.Sprintf("upload %s was completed at %s by %s, but its cost record failed, so no record counts it, and it is held "+
			"until %s: %s", termsafe.Line(r.UploadID), r.Completed.UTC().Format("2006-01-02 15:04 UTC"), who, until,
			AdoptText(r.Project, r.Location, r.UploadID, r.ReleaseCommand())) // #3018 review, round 5
	case r.Series:
		// #2988: its writer may resume it, and can't delete it.
		return fmt.Sprintf("upload %s, a ghostship cycle that failed, was left at %s by %s, and is held until %s: what it stored is "+
			"still in S3, an upload of its own that no record counts and the writer can't delete, so the writer's later cycles "+
			"keep it counted. %s", termsafe.Line(r.UploadID), left, who, until, CycleWaysText(r, true))
	case r.Refused:
		// #2880 review, round 4: its resume state is marked refused, or gone.
		// #2988: each delete after its checks (DeleteWaysText).
		return fmt.Sprintf("upload %s was left at %s by %s that stored data no record counts, and is held until %s: a check "+
			"refused its version, so no resume may complete it. %s", termsafe.Line(r.UploadID), left, who, until,
			DeleteWaysText(r, true))
	case r.StateRemoved:
		// #2880 review, round 6: its failure's cleanup removed its resume
		// state, and a PUT its run sent may be stored after the cleanup.
		return fmt.Sprintf("upload %s was left at %s by %s that failed and may have stored data no record counts, and is held "+
			"until %s: its cleanup removed its resume state, so no resume can finish it. %s", termsafe.Line(r.UploadID), left,
			who, until, DeleteWaysText(r, true))
	case r.NoResume:
		return fmt.Sprintf("upload %s was left at %s by %s that stored data no record counts, and is held until %s: its source "+
			"is gone, so it can't be resumed. %s", termsafe.Line(r.UploadID), left, who, until, DeleteWaysText(r, true))
	case r.Unconfirmed && r.Location != "":
		// #3018: S3 confirmed none of what its run sent as stored. Round 4:
		// said only of one that records its location, as `budget release`'s
		// help names the one a first dry run that finds nothing releases.
		return fmt.Sprintf("upload %s was left at %s by %s that may have stored data no record counts (S3 confirmed none of "+
			"its chunks or files as stored, but it sent writes S3 may hold), and is held until %s: resuming it (`cargoship "+
			"resume %s` there) records it, which settles the reservation. %s", termsafe.Line(r.UploadID), left, who, until,
			termsafe.Line(shellarg.Quote(r.UploadID)), DeleteWaysText(r, true))
	}
	return fmt.Sprintf("upload %s was left at %s by %s that stored data no record counts, and is held until %s: "+
		"resuming it (`cargoship resume %s` there) %s. %s", termsafe.Line(r.UploadID), left, who, until,
		termsafe.Line(shellarg.Quote(r.UploadID)), resumeSettles(r), DeleteWaysText(r, true)) // #3018 review, round 5
}

// StoppedReservationText is what a refusal, and `budget status`, say of r,
// a reservation whose run stopped renewing it, holding data that run
// stored that no record counts (GateReservation.Stopped, #2880 review,
// round 15): whose it is, when it expired, until when it is counted, and
// the ways on, as for a left one (leftReservationText). Its upload and
// host are another writer's, from the shared store, so each is shown as
// one line of a terminal can show it (termsafe.Line).
func StoppedReservationText(r GateReservation) string {
	name, on := "reservation "+termsafe.Line(r.ID), ""
	if r.UploadID != "" {
		name = "upload " + termsafe.Line(r.UploadID) + "'s reservation"
	}
	if r.Host != "" {
		on = " on " + termsafe.Line(r.Host)
	}
	release := r.ReleaseCommand() // #3018 review, round 5
	stored := "stored data"
	if r.Unconfirmed { // #3018
		stored = "may have stored data"
	}
	text := fmt.Sprintf("%s, made by a run%s that %s no record counts, was last renewed until %s: the run "+
		"stopped renewing it, as one that died or couldn't write to the budget store does, without leaving it. It is "+
		"counted, as a left reservation is, until %s: ", name, on, stored, r.Expires.UTC().Format("2006-01-02 15:04 UTC"),
		r.CountedUntil().UTC().Format("2006-01-02 15:04 UTC"))
	switch {
	case r.UploadID == "":
		return text + fmt.Sprintf("once that data is deleted or counted, `%s` removes it", release)
	case !r.Completed.IsZero():
		return text + fmt.Sprintf("its upload was completed at %s, but its cost record failed: %s", // #3013
			r.Completed.UTC().Format("2006-01-02 15:04 UTC"), AdoptText(r.Project, r.Location, r.UploadID, release))
	case r.Series:
		return text + "it is a ghostship cycle's, and what it stored is still in S3, an upload of its own that no record " +
			"counts and the writer can't delete, so the writer's later cycles keep it counted. " + CycleWaysText(r, true)
	case r.Refused:
		return text + "a check refused its version, so no resume may complete it. " + DeleteWaysText(r, true)
	case r.StateRemoved:
		return text + "its failure's cleanup removed its resume state, so no resume can finish it. " + DeleteWaysText(r, true)
	case r.NoResume:
		return text + "its source is gone, so it can't be resumed. " + DeleteWaysText(r, true)
	}
	there := ""
	if r.Host != "" {
		there = " there"
	}
	return text + fmt.Sprintf("once that run is gone, resuming the upload (`cargoship resume %s`%s) %s. %s",
		termsafe.Line(shellarg.Quote(r.UploadID)), there, resumeSettles(r), DeleteWaysText(r, true)) // #3018 review, round 5
}
