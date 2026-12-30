// Package cost provides budget enforcement functionality
package cost

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// periodCumulative is the PeriodType of a project budget status. A project
// budget is cumulative: the gate compares everything recorded for the project
// with its limits, and nothing resets (#1247).
const periodCumulative = "cumulative"

// projectionDays is how many days ahead a project budget status carries its
// daily rates.
const projectionDays = 30

// BudgetStatus represents the current status of a budget.
//
// For a project budget (PeriodType "cumulative") the window is the project's
// recorded history: PeriodStart is the date of its first record, PeriodEnd is
// empty because the budget never ends, DaysElapsed and TotalDays are the
// calendar days from PeriodStart through today, and DaysRemaining is 0. The
// daily rates are the totals averaged over those days, and the projected
// figures carry them ProjectionDays forward from today. For a legacy budget
// period, the fields describe that period.
type BudgetStatus struct {
	// Budget identification
	ProjectID   string `json:"project_id,omitempty"` // Empty for global budget
	BudgetType  string `json:"budget_type"`          // "global" or "project"
	PeriodType  string `json:"period_type"`          // "cumulative" for a project; a legacy period's type otherwise
	PeriodStart string `json:"period_start"`         // ISO 8601 date; a project's first record ("" before any)
	PeriodEnd   string `json:"period_end"`           // ISO 8601 date; "" for a cumulative budget

	// Budget limits and usage. CurrentSpend is net of the contract pricing
	// (#1391), what the budget is enforced on; CurrentSpendListNet is it at
	// list prices and net, and the savings. AlertThreshold is the threshold
	// AlertTriggered was judged on: for a project whose own is 0, a budget
	// period's (projectBudgetStatusAt). Its alerts report it (#1609).
	MaxBudget           float64          `json:"max_budget"`
	CurrentSpend        float64          `json:"current_spend"`
	CurrentSpendListNet pricelist.Amount `json:"current_spend_list_net"`
	BudgetRemaining     float64          `json:"budget_remaining"`
	BudgetUsed          float64          `json:"budget_used"`     // Percentage (0.0-1.0)
	AlertThreshold      float64          `json:"alert_threshold"` // Percentage (0.0-1.0)

	// Time tracking, in calendar days
	DaysElapsed   int `json:"days_elapsed"`
	DaysRemaining int `json:"days_remaining"`
	TotalDays     int `json:"total_days"`

	// Burn rate and projections
	DailyBurnRate     float64 `json:"daily_burn_rate"`
	ProjectedEOPSpend float64 `json:"projected_eop_spend"` // At the period's end; for a project, ProjectionDays from today
	WillExceedBudget  bool    `json:"will_exceed_budget"`  // ProjectedEOPSpend is over MaxBudget
	TargetDailyRate   float64 `json:"target_daily_rate"`   // The daily spend that would reach MaxBudget at the projection's end
	ProjectionDays    int     `json:"projection_days,omitempty"`

	// Status flags
	OverBudget     bool   `json:"over_budget"`
	AlertTriggered bool   `json:"alert_triggered"`
	Currency       string `json:"currency"`

	// Volume quota tracking (if enabled)
	MaxVolumeGB          float64 `json:"max_volume_gb,omitempty"` // 0 = unlimited
	CurrentVolumeGB      float64 `json:"current_volume_gb,omitempty"`
	VolumeRemaining      float64 `json:"volume_remaining,omitempty"`
	VolumeUsed           float64 `json:"volume_used,omitempty"`            // Percentage (0.0-1.0)
	VolumeAlertThreshold float64 `json:"volume_alert_threshold,omitempty"` // Percentage (0.0-1.0)
	DailyVolumeBurnRate  float64 `json:"daily_volume_burn_rate,omitempty"` // GB/day
	ProjectedEOPVolume   float64 `json:"projected_eop_volume,omitempty"`   // GB, projected as ProjectedEOPSpend is
	WillExceedVolume     bool    `json:"will_exceed_volume,omitempty"`
	OverVolume           bool    `json:"over_volume,omitempty"`
	VolumeAlertTriggered bool    `json:"volume_alert_triggered,omitempty"`

	// Optional grant information
	GrantName      string `json:"grant_name,omitempty"`
	EnableRollover bool   `json:"enable_rollover,omitempty"`

	// Window is the budget's window (#1474): a project's budget_period, or
	// the accrual ledger's global_period for the global budget; nil for a
	// global status with no global budget. The budget gate enforces the
	// cost budget on it (Window.Enforced, #1475); the figures above are the
	// records', cumulative, which the volume quota is enforced on.
	Window *BudgetWindowStatus `json:"window,omitempty"`
	// WindowAccrued is what the accrual ledger accrued in Window so far, at
	// list prices and net; nil when the ledger can't be used
	// (Window.Unavailable says why).
	WindowAccrued *pricelist.Amount `json:"window_accrued,omitempty"`

	// Reservations are the budget gate's reservations this budget counts
	// (#2880 review): uploads in flight, and the runs that stopped with
	// data no record counts, which last up to LeftReservationTTL. `budget
	// status` sets them (Manager.GateReservations); none here otherwise.
	Reservations []GateReservation `json:"reservations,omitempty"`
	// ReservationsUnreadable is why the budget gate's reservations can't
	// be read at all, "" when they can (#3025). `budget status` sets it,
	// with none listed: the budget can't be judged then, and every upload
	// a cost budget or volume quota applies to is refused until they can
	// be read.
	ReservationsUnreadable string `json:"reservations_unreadable,omitempty"`
}

// BudgetExceededError represents an error when budget would be exceeded.
//
// The gate's (CheckWindowBudgets, #1475) has the projection it refused on:
// CurrentSpend is the window's total without the upload (accrued, and the
// data stored kept to the window's end), AdditionalCost the upload's
// storage to it and its requests, and ProjectedSpend their sum, each net.
// CheckProjectBudget's has none: its figures are the recorded spend.
type BudgetExceededError struct {
	ProjectID      string
	BudgetType     string // "global" or "project"
	MaxBudget      float64
	CurrentSpend   float64
	AdditionalCost float64
	ProjectedSpend float64
	Overage        float64
	Currency       string

	// Projection is the projected window total the gate refused on; nil for
	// a refusal on the recorded spend.
	Projection *Projection
	// Since is the day of the first accrual a lifetime window counts from;
	// zero for another window, or before any.
	Since time.Time
	// Unsupported says why the budget's stored period counts as lifetime
	// (WindowOf); empty for a period this build supports.
	Unsupported string
}

// Error names the budget and its amounts, each to the cent or, under a cent,
// to its first two significant digits (smallAmount): for the gate's, its
// window and each term of the projection.
func (e *BudgetExceededError) Error() string {
	if !finiteAmount(e.ProjectedSpend) || math.IsNaN(e.MaxBudget) { // as overLimit judges it
		kind, subject := "project budget", fmt.Sprintf("project %q's", e.ProjectID)
		if e.ProjectID == "" {
			kind, subject = "global budget", "the global"
		}
		return unjudgedText(kind, subject+" spend projected with this upload", "its budget", e.ProjectedSpend,
			e.MaxBudget, e.Currency)
	}
	if e.Projection != nil {
		return e.projectionText()
	}
	at := amountsAt(e.MaxBudget, e.CurrentSpend, e.AdditionalCost, e.ProjectedSpend, e.Overage) // #3021
	if e.ProjectID != "" {
		return fmt.Sprintf(
			"project budget exceeded: project=%s, max_budget=%s %s, current_spend=%s %s, "+
				"additional_cost=%s %s, projected_spend=%s %s, overage=%s %s",
			e.ProjectID, at(e.MaxBudget), e.Currency, at(e.CurrentSpend), e.Currency,
			at(e.AdditionalCost), e.Currency, at(e.ProjectedSpend), e.Currency,
			at(e.Overage), e.Currency,
		)
	}
	return fmt.Sprintf(
		"global budget exceeded: max_budget=%s %s, current_spend=%s %s, "+
			"additional_cost=%s %s, projected_spend=%s %s, overage=%s %s",
		at(e.MaxBudget), e.Currency, at(e.CurrentSpend), e.Currency,
		at(e.AdditionalCost), e.Currency, at(e.ProjectedSpend), e.Currency,
		at(e.Overage), e.Currency,
	)
}

// smallAmount formats an amount for a refusal: to two decimals, or, when that
// would read 0.00 for an amount that isn't zero, to its first two significant
// digits (0.0040 for 0.004). #1688: a refusal for an overage under a cent read
// "overage=0.00 USD", so it showed no reason, and a few MB over a volume quota
// read 0.00 GB the same way.
func smallAmount(v float64) string {
	return formatAmount(v, amountDecimals(v))
}

// maxAmountDecimals is the most decimals a refusal gives an amount (#3059
// review): floating-point noise, as 0.1 + 0.2 over a budget of 0.3, is an
// overage of 5.55e-17, which read every amount to 18 decimals.
const maxAmountDecimals = 6

// amountDecimals is how many decimals smallAmount gives v, at most
// maxAmountDecimals.
func amountDecimals(v float64) int {
	s := strconv.FormatFloat(v, 'f', 2, 64)
	if v == 0 || (s != "0.00" && s != "-0.00") {
		return 2
	}
	return min(maxAmountDecimals, 1-int(math.Floor(math.Log10(math.Abs(v)))))
}

// formatAmount formats v to d decimals. An amount that isn't zero, but
// reads as zero there, says how near it is (#3059 review): "less than
// 0.000001", so an overage never reads as none.
func formatAmount(v float64, d int) string {
	s := strconv.FormatFloat(v, 'f', d, 64)
	if v == 0 || strings.Trim(s, "-0.") != "" {
		return s
	}
	least := strconv.FormatFloat(math.Pow10(-d), 'f', d, 64)
	if v < 0 {
		return "more than -" + least
	}
	return "less than " + least
}

// amountsAt formats the amounts of one refusal (#3021): each of vs at one
// precision, the most decimals any of them needs (amountDecimals), so a
// total, the budget it is over and its overage read alike; and any other
// amount at that, or at its own, where that needs more. A refusal rounded
// its total and its budget to cents and its overage to two significant
// digits: "projected at 0.01 USD with this upload, 0.0040 USD over its
// budget of 0.01 USD".
func amountsAt(vs ...float64) func(float64) string {
	d := 2
	for _, v := range vs {
		d = max(d, amountDecimals(v))
	}
	return func(v float64) string { return formatAmount(v, max(d, amountDecimals(v))) }
}

// VolumeQuotaExceededError represents an error when volume quota would be exceeded
type VolumeQuotaExceededError struct {
	ProjectID       string
	QuotaType       string // "global" or "project"
	MaxVolumeGB     float64
	CurrentVolumeGB float64
	// ReservedGB is the volume of the uploads in flight that other gates
	// let through and whose records don't count them yet (#2947): the
	// budget gate's reservations in the quota's scope, which
	// ProjectedVolume counts too. ReservedUploads is how many uploads it
	// is of, and ReservedLeft, of them, those whose runs left them, or
	// stopped renewing them, with data stored that no record counts, and
	// ReservedBeyond those dated past what a gate writes (#3002).
	ReservedGB      float64
	ReservedUploads int
	ReservedLeft    []GateReservation
	ReservedBeyond  []GateReservation
	AdditionalGB    float64
	ProjectedVolume float64
	Overage         float64
}

// Error names the quota and its volumes, formatted as BudgetExceededError's
// amounts are (smallAmount), and the uploads in flight it counted.
func (e *VolumeQuotaExceededError) Error() string {
	if !finiteAmount(e.ProjectedVolume) || math.IsNaN(e.MaxVolumeGB) { // as overLimit judges it
		kind, subject := "project volume quota", fmt.Sprintf("project %q's", e.ProjectID)
		if e.ProjectID == "" {
			kind, subject = "global volume quota", "the global"
		}
		return unjudgedText(kind, subject+" volume projected with this upload", "its quota", e.ProjectedVolume,
			e.MaxVolumeGB, "GB")
	}
	at := amountsAt(e.MaxVolumeGB, e.CurrentVolumeGB, e.AdditionalGB, e.ProjectedVolume, e.Overage) // #3021
	reserved := ""
	if e.ReservedUploads > 0 {
		reserved = ", reserved_volume=" + at(e.ReservedGB) + " GB"
	}
	if e.ProjectID != "" {
		return fmt.Sprintf(
			"project volume quota exceeded: project=%s, max_volume=%s GB, current_volume=%s GB%s, "+
				"additional_volume=%s GB, projected_volume=%s GB, overage=%s GB",
			e.ProjectID, at(e.MaxVolumeGB), at(e.CurrentVolumeGB), reserved,
			at(e.AdditionalGB), at(e.ProjectedVolume), at(e.Overage),
		) + e.inFlightText()
	}
	return fmt.Sprintf(
		"global volume quota exceeded: max_volume=%s GB, current_volume=%s GB%s, "+
			"additional_volume=%s GB, projected_volume=%s GB, overage=%s GB",
		at(e.MaxVolumeGB), at(e.CurrentVolumeGB), reserved,
		at(e.AdditionalGB), at(e.ProjectedVolume), at(e.Overage),
	) + e.inFlightText()
}

// inFlightText is what a refusal says of the uploads in flight it counted
// (#2947), as a cost budget's does: how many, each left one's way on (one
// dated past what a gate writes that DatedBeyondText gives the ways on of,
// only those: #3058 review, round 6), and,
// when the volume recorded is under the quota but it and they alone are
// over it, that every upload is refused until one of them ends. "" for
// none.
func (e *VolumeQuotaExceededError) inFlightText() string {
	if e.ReservedUploads == 0 {
		return ""
	}
	uploads := "uploads in flight that other gates let through, reserved until their records count them"
	if e.ReservedUploads == 1 {
		uploads = "upload in flight that another gate let through, reserved until its record counts it"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n  reserved_volume is %d %s", e.ReservedUploads, uploads)
	for _, r := range e.ReservedLeft {
		if r.DatedBeyondGivesWaysOn() {
			continue // #3058 review, round 6: its DatedBeyondText, below, gives its ways on
		}
		fmt.Fprintf(&b, "\n    %s", leftReservationText(r))
	}
	for _, r := range e.ReservedBeyond {
		fmt.Fprintf(&b, "\n    %s", DatedBeyondText(r)) // #3002
	}
	if held := e.CurrentVolumeGB + e.ReservedGB; !overLimit(e.CurrentVolumeGB, e.MaxVolumeGB) && overLimit(held, e.MaxVolumeGB) { // #3066
		fmt.Fprintf(&b, "\nthe volume recorded and the uploads in flight reach %s GB, so every upload is refused until one of them "+
			"ends and its record counts what it stored, or its reservation expires; retry then. `cargoship budget status "+
			"--global` shows each, with until when it is counted", smallAmount(held))
	}
	return b.String()
}

// volumeInFlight is what a volume quota counts of the uploads in flight
// (#2947): the volume of the budget gate's reservations in its scope, how
// many uploads they are, those whose runs left them, or stopped renewing
// them, and those dated past what a gate writes (#3002).
type volumeInFlight struct {
	gb      float64
	uploads int
	left    []GateReservation
	beyond  []GateReservation
}

// volumeInFlightOf is what a volume quota counts of rs, the gate's judged
// reservations in its scope.
func volumeInFlightOf(rs []budgetReservation) volumeInFlight {
	var in volumeInFlight
	for _, r := range rs {
		in.gb += r.volumeGB()
		in.uploads++
		if !r.Left.IsZero() || r.stopped {
			in.left = append(in.left, gateReservationOf(r))
		}
		if !r.beyond.IsZero() {
			in.beyond = append(in.beyond, gateReservationOf(r)) // #3002
		}
	}
	return in
}

// exceeded is the refusal of additionalGB against a quota of maxGB with
// currentGB recorded and in, the uploads in flight, counted; nil when they
// fit it, as overLimit judges it (#3066).
func (in volumeInFlight) exceeded(projectID, quotaType string, maxGB, currentGB, additionalGB float64) error {
	projected := currentGB + in.gb + additionalGB
	if !overLimit(projected, maxGB) {
		return nil
	}
	return &VolumeQuotaExceededError{
		ProjectID:       projectID,
		QuotaType:       quotaType,
		MaxVolumeGB:     maxGB,
		CurrentVolumeGB: currentGB,
		ReservedGB:      in.gb,
		ReservedUploads: in.uploads,
		ReservedLeft:    in.left,
		ReservedBeyond:  in.beyond,
		AdditionalGB:    additionalGB,
		ProjectedVolume: projected,
		Overage:         projected - maxGB,
	}
}

// CheckProjectBudget checks if a project would exceed its cost budget, then the
// global cost limits. A cost limit of 0 means unlimited (#1030), so a
// volume-only budget (`budget set p --volume 500`) never blocks on cost.
// Returns nil if within limits, a *BudgetExceededError otherwise.
func (m *Manager) CheckProjectBudget(projectID string, additionalCost float64) error {
	// Check if project has a specific budget configured
	projectBudget, hasProjectBudget := m.config.ProjectBudgets[projectID]

	if !hasProjectBudget || projectBudget.MaxBudget <= 0 {
		// No project cost cap: only the global limits apply.
		return m.checkGlobalBudget(additionalCost)
	}

	// Get current project spending
	currentSpend := m.reporter.GetProjectCosts(projectID)
	projectedSpend := currentSpend + additionalCost

	// Check if projected spend would exceed project budget (#3066: by more
	// than its rounding)
	if overLimit(projectedSpend, projectBudget.MaxBudget) {
		overage := projectedSpend - projectBudget.MaxBudget
		return &BudgetExceededError{
			ProjectID:      projectID,
			BudgetType:     "project",
			MaxBudget:      projectBudget.MaxBudget,
			CurrentSpend:   currentSpend,
			AdditionalCost: additionalCost,
			ProjectedSpend: projectedSpend,
			Overage:        overage,
			Currency:       m.config.Pricing.Currency,
		}
	}

	// Project budget check passed, also check global budget
	return m.checkGlobalBudget(additionalCost)
}

// CheckProjectVolumeQuota checks if a project would exceed its volume quota
// Returns nil if within quota, VolumeQuotaExceededError otherwise. With the
// budgets read from the S3 store's local mirror, a quota that applies can't
// be enforced, and it refuses with a *BudgetUnenforceableError (#1987
// review, round 3, M1).
func (m *Manager) CheckProjectVolumeQuota(projectID string, additionalGB float64) error {
	return m.checkVolumeQuotas(projectID, nil, additionalGB)
}

// checkVolumeQuotas is CheckProjectVolumeQuota with reserved, the
// reservations of other gates the budget gate counts (#2947), each counted
// in each quota whose scope it falls in: a project's quota counts its
// project's, and the global volume ceiling and the active budget period's
// quota every project's, as a cost budget counts them (reservedIn).
func (m *Manager) checkVolumeQuotas(projectID string, reserved []budgetReservation, additionalGB float64) error {
	if err := m.volumeQuotaFromMirror(projectID); err != nil {
		return err
	}
	global := volumeInFlightOf(reserved)
	// Check if project has a specific volume quota configured
	projectBudget, hasProjectBudget := m.config.ProjectBudgets[projectID]

	if !hasProjectBudget || projectBudget.MaxVolumeGB == 0 {
		// No project-specific volume quota, check against global quota
		return m.checkGlobalVolumeQuota(global, additionalGB)
	}

	in := volumeInFlightOf(reservedIn(reserved, projectID, false))
	if err := in.exceeded(projectID, "project", projectBudget.MaxVolumeGB, m.reporter.GetProjectVolume(projectID), additionalGB); err != nil {
		return err
	}

	// Project quota check passed, also check global quota
	return m.checkGlobalVolumeQuota(global, additionalGB)
}

// checkGlobalVolumeQuota checks if an operation would exceed the global
// volume quota, with in, the uploads in flight, counted (#2947).
func (m *Manager) checkGlobalVolumeQuota(in volumeInFlight, additionalGB float64) error {
	// Persisted global/team volume ceiling across all projects (#246 PR2),
	// enforced in addition to any budget-period quota.
	if err := m.checkGlobalVolumeCeiling(in, additionalGB); err != nil {
		return err
	}

	// Check if budget periods are configured (new system)
	if len(m.config.BudgetPeriods) > 0 {
		return m.checkBudgetPeriodVolume(in, additionalGB)
	}

	// No global volume quota configured (legacy system has no volume quotas)
	return nil
}

// checkBudgetPeriodVolume checks against the active budget period's volume
// quota, with in, the uploads in flight, counted (#2947): their records
// fall in the period they end in.
func (m *Manager) checkBudgetPeriodVolume(in volumeInFlight, additionalGB float64) error {
	activeIndex := m.config.ActiveBudgetPeriodIndex
	if activeIndex < 0 || activeIndex >= len(m.config.BudgetPeriods) {
		activeIndex = 0
	}

	budgetPeriod := m.config.BudgetPeriods[activeIndex]

	// If MaxVolumeGB is 0, volume quota is unlimited
	if budgetPeriod.MaxVolumeGB == 0 {
		return nil
	}

	// Get period bounds and current volume
	now := time.Now()
	start, end, err := budgetPeriod.GetPeriodBounds(now)
	if err != nil {
		m.logger.Warn("Failed to get budget period bounds for volume check", "error", err)
		return nil // Don't block on error
	}

	return in.exceeded("", "global", budgetPeriod.MaxVolumeGB, m.reporter.GetCurrentPeriodVolume(start, end), additionalGB)
}

// checkGlobalBudget checks if an operation would exceed the global budget
func (m *Manager) checkGlobalBudget(additionalCost float64) error {
	// Persisted global/team cost ceiling across all projects (#246 PR2),
	// enforced in addition to any budget-period cap.
	if err := m.checkGlobalBudgetCeiling(additionalCost); err != nil {
		return err
	}

	// Check if budget periods are configured (new system)
	if len(m.config.BudgetPeriods) > 0 {
		return m.checkBudgetPeriod(additionalCost)
	}

	// Fall back to the legacy monthly budget; 0 means none is set (#1030).
	if m.config.MaxMonthlyBudget <= 0 {
		return nil
	}
	currentSpend := m.GetCurrentMonthSpend()
	projectedSpend := currentSpend + additionalCost

	if overLimit(projectedSpend, m.config.MaxMonthlyBudget) { // #3066
		overage := projectedSpend - m.config.MaxMonthlyBudget
		return &BudgetExceededError{
			BudgetType:     "global",
			MaxBudget:      m.config.MaxMonthlyBudget,
			CurrentSpend:   currentSpend,
			AdditionalCost: additionalCost,
			ProjectedSpend: projectedSpend,
			Overage:        overage,
			Currency:       m.config.Pricing.Currency,
		}
	}

	return nil
}

// checkBudgetPeriod checks against the active budget period
func (m *Manager) checkBudgetPeriod(additionalCost float64) error {
	activeIndex := m.config.ActiveBudgetPeriodIndex
	if activeIndex < 0 || activeIndex >= len(m.config.BudgetPeriods) {
		activeIndex = 0
	}

	budgetPeriod := m.config.BudgetPeriods[activeIndex]
	if budgetPeriod.MaxBudget <= 0 {
		return nil // no cost cap on this period (#1030)
	}
	currentSpend := m.GetCurrentMonthSpend() // TODO: Should filter by period, not just month
	projectedSpend := currentSpend + additionalCost

	if overLimit(projectedSpend, budgetPeriod.MaxBudget) { // #3066
		overage := projectedSpend - budgetPeriod.MaxBudget
		return &BudgetExceededError{
			BudgetType:     "global",
			MaxBudget:      budgetPeriod.MaxBudget,
			CurrentSpend:   currentSpend,
			AdditionalCost: additionalCost,
			ProjectedSpend: projectedSpend,
			Overage:        overage,
			Currency:       m.config.Pricing.Currency,
		}
	}

	return nil
}

// GetProjectBudgetStatus returns the current budget status for a project.
//
// A project budget is cumulative (#1247): CheckProjectBudget and
// CheckProjectVolumeQuota compare everything recorded for the project with its
// limits, and nothing resets. The status reports those same totals over the
// project's recorded history, from the date of its first record through today,
// in calendar days. The daily rates are averaged over that history, and the
// projection carries them projectionDays forward. It used to place the
// all-time totals in a monthly period and divide them by the days elapsed this
// month, so spend from earlier months inflated the burn rate and the
// projection, and a budget never reset as the period implied.
func (m *Manager) GetProjectBudgetStatus(projectID string) (*BudgetStatus, error) {
	return m.projectBudgetStatusAt(projectID, time.Now())
}

// projectBudgetStatusAt is GetProjectBudgetStatus as of now.
func (m *Manager) projectBudgetStatusAt(projectID string, now time.Time) (*BudgetStatus, error) {
	projectBudget, hasProjectBudget := m.config.ProjectBudgets[projectID]
	if !hasProjectBudget {
		return nil, fmt.Errorf("no budget configured for project: %s", projectID)
	}

	// The totals the gate enforces. A budget can be set before any spend is
	// recorded (fresh `budget set`), in which case there is no history yet and
	// nothing to average or project (#241).
	currentSpend := m.reporter.GetProjectCosts(projectID)
	currentVolumeGB := m.reporter.GetProjectVolume(projectID)
	var historyStart string
	historyDays := 0
	if summary, err := m.reporter.GetProjectSummary(projectID); err == nil {
		first := summary.FirstUpload.In(now.Location())
		historyStart = first.Format("2006-01-02")
		// The first record's date is day 1; a clock behind the record still
		// leaves one day to divide by.
		historyDays = max(config.CalendarDaysBetween(first, now)+1, 1)
	}

	burnRate := 0.0
	if historyDays > 0 {
		burnRate = currentSpend / float64(historyDays)
	}
	projectedSpend := currentSpend + burnRate*projectionDays

	// Cost usage only exists against a cost cap. A MaxBudget of 0 is unlimited
	// (#1030): it reads as not over budget, as enforcement treats it, rather
	// than as a NaN/Inf ratio that `budget status --json` cannot encode.
	var budgetUsed, remaining, targetDailyRate float64
	willExceed := false
	if limitSet(projectBudget.MaxBudget) {
		budgetUsed = currentSpend / projectBudget.MaxBudget
		remaining = projectBudget.MaxBudget - currentSpend
		willExceed = config.ProjectionExceeds(projectedSpend, projectBudget.MaxBudget) // #2556's review
		targetDailyRate = max(remaining, 0) / projectionDays
	}

	// Volume metrics
	volumeUsed := 0.0
	volumeRemaining := 0.0
	dailyVolumeBurnRate := 0.0
	projectedVolume := 0.0
	volumeAlertTriggered := false
	overVolume := false
	willExceedVolume := false

	if limitSet(projectBudget.MaxVolumeGB) {
		volumeUsed = currentVolumeGB / projectBudget.MaxVolumeGB
		volumeRemaining = projectBudget.MaxVolumeGB - currentVolumeGB
		overVolume = overLimit(currentVolumeGB, projectBudget.MaxVolumeGB) // #3066
		// #1609: a threshold of 0 is no threshold alert, as for the ceiling.
		volumeAlertTriggered = alertsPast(currentVolumeGB, projectBudget.MaxVolumeGB, projectBudget.VolumeAlertThreshold)
		if historyDays > 0 {
			dailyVolumeBurnRate = currentVolumeGB / float64(historyDays)
		}
		projectedVolume = currentVolumeGB + dailyVolumeBurnRate*projectionDays
		willExceedVolume = config.ProjectionExceeds(projectedVolume, projectBudget.MaxVolumeGB)
	}

	// A legacy budget period configured for the project, or the active global
	// one, still supplies a default alert threshold and a grant name. It no
	// longer bounds the totals: enforcement never honoured it.
	//
	// The default is why a project's cost threshold of 0 is not always "no
	// threshold alert": with a period that applies, 0 takes the period's
	// alert_threshold. The store can't tell a 0 that was set from one that
	// wasn't (alert_threshold is omitempty), and a set flag in
	// config.ProjectBudget would reach every reader and writer of it, so the
	// fallback stays, and the budgets guide says when it applies (the review's
	// round 4). `budget set --period` writes a project's period (#1474) with
	// an alert_threshold of 0, so its fallback is no threshold alert, as with
	// no period, and it keeps a replaced period's threshold and grant name
	// (WindowSpec.replacing); the CLI reads no config-file periods. The
	// volume threshold has no fallback.
	period := m.configuredBudgetPeriod(projectBudget)
	// The window is the project's own period, never a config file's.
	window, accrued := m.accrualBook().windowOf(projectBudget.BudgetPeriod, projectID, false)
	alertThreshold := projectBudget.AlertThreshold
	grantName := ""
	if period != nil {
		if alertThreshold == 0 {
			alertThreshold = period.AlertThreshold
		}
		grantName = period.GrantName
	}

	return &BudgetStatus{
		ProjectID:   projectID,
		BudgetType:  "project",
		PeriodType:  periodCumulative,
		PeriodStart: historyStart,

		MaxBudget:           projectBudget.MaxBudget,
		CurrentSpend:        currentSpend,
		CurrentSpendListNet: m.reporter.GetProjectAmount(projectID),
		BudgetRemaining:     remaining,
		BudgetUsed:          budgetUsed,
		AlertThreshold:      alertThreshold,
		Currency:            m.config.Pricing.Currency,

		DaysElapsed: historyDays,
		TotalDays:   historyDays,

		DailyBurnRate:     burnRate,
		ProjectedEOPSpend: projectedSpend,
		WillExceedBudget:  willExceed,
		TargetDailyRate:   targetDailyRate,
		ProjectionDays:    projectionDays,

		OverBudget:     limitSet(projectBudget.MaxBudget) && overLimit(currentSpend, projectBudget.MaxBudget), // #3066
		AlertTriggered: alertsPast(currentSpend, projectBudget.MaxBudget, alertThreshold),

		// Volume quota fields
		MaxVolumeGB:          projectBudget.MaxVolumeGB,
		CurrentVolumeGB:      currentVolumeGB,
		VolumeRemaining:      volumeRemaining,
		VolumeUsed:           volumeUsed,
		VolumeAlertThreshold: projectBudget.VolumeAlertThreshold,
		DailyVolumeBurnRate:  dailyVolumeBurnRate,
		ProjectedEOPVolume:   projectedVolume,
		OverVolume:           overVolume,
		VolumeAlertTriggered: volumeAlertTriggered,
		WillExceedVolume:     willExceedVolume,

		GrantName: grantName,

		Window:        window,
		WindowAccrued: accrued,
	}, nil
}

// configuredBudgetPeriod returns the legacy budget period that applies to a
// project budget: its own, else the active global one, else nil.
func (m *Manager) configuredBudgetPeriod(pb config.ProjectBudget) *config.BudgetPeriod {
	if pb.BudgetPeriod != nil {
		return pb.BudgetPeriod
	}
	if len(m.config.BudgetPeriods) == 0 {
		return nil
	}
	i := m.config.ActiveBudgetPeriodIndex
	if i < 0 || i >= len(m.config.BudgetPeriods) {
		i = 0
	}
	return &m.config.BudgetPeriods[i]
}

// GetGlobalBudgetStatus returns the current global budget status
// This is a convenience wrapper around the existing GetBudgetStatus method
func (m *Manager) GetGlobalBudgetStatus() *BudgetStatus {
	legacyStatus := m.GetBudgetStatus()

	// Convert legacy map to BudgetStatus struct
	status := &BudgetStatus{
		BudgetType: "global",
		Currency:   m.config.Pricing.Currency,
	}

	// Extract values from map
	if v, ok := legacyStatus["period_type"].(string); ok {
		status.PeriodType = v
	}
	if v, ok := legacyStatus["period_start"].(string); ok {
		status.PeriodStart = v
	}
	if v, ok := legacyStatus["period_end"].(string); ok {
		status.PeriodEnd = v
	}
	if v, ok := legacyStatus["max_budget"].(float64); ok {
		status.MaxBudget = v
	}
	if v, ok := legacyStatus["current_spend"].(float64); ok {
		status.CurrentSpend = v
	}
	if v, ok := legacyStatus["current_spend_list_net"].(pricelist.Amount); ok {
		status.CurrentSpendListNet = v
	}
	if v, ok := legacyStatus["budget_remaining"].(float64); ok {
		status.BudgetRemaining = v
	}
	if v, ok := legacyStatus["budget_used"].(float64); ok {
		status.BudgetUsed = v
	}
	if v, ok := legacyStatus["alert_threshold"].(float64); ok {
		status.AlertThreshold = v
	}
	if v, ok := legacyStatus["days_elapsed"].(int); ok {
		status.DaysElapsed = v
	}
	if v, ok := legacyStatus["days_remaining"].(int); ok {
		status.DaysRemaining = v
	}
	if v, ok := legacyStatus["total_days"].(int); ok {
		status.TotalDays = v
	}
	if v, ok := legacyStatus["daily_burn_rate"].(float64); ok {
		status.DailyBurnRate = v
	}
	if v, ok := legacyStatus["projected_eop_spend"].(float64); ok {
		status.ProjectedEOPSpend = v
	}
	if v, ok := legacyStatus["will_exceed_budget"].(bool); ok {
		status.WillExceedBudget = v
	}
	if v, ok := legacyStatus["target_daily_rate"].(float64); ok {
		status.TargetDailyRate = v
	}
	if v, ok := legacyStatus["over_budget"].(bool); ok {
		status.OverBudget = v
	}
	if v, ok := legacyStatus["alert_triggered"].(bool); ok {
		status.AlertTriggered = v
	}
	// A budget period's volume quota (#1716; addPeriodVolume).
	for key, field := range map[string]*float64{
		"max_volume_gb":          &status.MaxVolumeGB,
		"current_volume_gb":      &status.CurrentVolumeGB,
		"volume_remaining":       &status.VolumeRemaining,
		"volume_used":            &status.VolumeUsed,
		"volume_alert_threshold": &status.VolumeAlertThreshold,
		"daily_volume_burn_rate": &status.DailyVolumeBurnRate,
		"projected_eop_volume":   &status.ProjectedEOPVolume,
	} {
		if v, ok := legacyStatus[key].(float64); ok {
			*field = v
		}
	}
	for key, field := range map[string]*bool{
		"over_volume":            &status.OverVolume,
		"volume_alert_triggered": &status.VolumeAlertTriggered,
		"will_exceed_volume":     &status.WillExceedVolume,
	} {
		if v, ok := legacyStatus[key].(bool); ok {
			*field = v
		}
	}
	if v, ok := legacyStatus["grant_name"].(string); ok {
		status.GrantName = v
	}
	if v, ok := legacyStatus["enable_rollover"].(bool); ok {
		status.EnableRollover = v
	}

	return status
}

// ListProjectBudgets returns all configured project budgets
func (m *Manager) ListProjectBudgets() []config.ProjectBudget {
	budgets := make([]config.ProjectBudget, 0, len(m.config.ProjectBudgets))
	for _, budget := range m.config.ProjectBudgets {
		budgets = append(budgets, budget)
	}
	return budgets
}

// ProjectBudget returns projectID's budget, and whether it has one. Its
// period is a copy.
func (m *Manager) ProjectBudget(projectID string) (config.ProjectBudget, bool) {
	b, ok := m.config.ProjectBudgets[projectID]
	b.BudgetPeriod = clonePeriod(b.BudgetPeriod)
	return b, ok
}

// Default alert thresholds of a budget created without its own (#1307).
const (
	// DefaultCostAlertThreshold is the cost alert fraction a new budget gets.
	DefaultCostAlertThreshold = 0.8
	// DefaultVolumeAlertThreshold is the volume alert fraction a new budget gets.
	DefaultVolumeAlertThreshold = 0.75
)

// BudgetLimitsUpdate is a partial update to a budget's limits (#1307). A nil
// field keeps the budget's current value, or for a budget that doesn't exist
// yet its default: 0 (unlimited) for MaxBudget and MaxVolumeGB,
// DefaultCostAlertThreshold and DefaultVolumeAlertThreshold for the alerts,
// and the calendar month for Window (P2). A limit set to 0 is cleared
// (unlimited).
type BudgetLimitsUpdate struct {
	MaxBudget            *float64
	MaxVolumeGB          *float64
	AlertThreshold       *float64
	VolumeAlertThreshold *float64
	// Window is the budget's window (#1474), as ParseWindowSpec gives it. A
	// budget that exists keeps its own when it is nil: one set before
	// windows has none, which is lifetime, and stays so, with nothing
	// written (P3).
	Window *WindowSpec
}

// apply writes the fields u sets into the four limits.
func (u BudgetLimitsUpdate) apply(maxBudget, maxVolumeGB, alert, volumeAlert *float64) {
	for _, f := range []struct{ from, to *float64 }{
		{u.MaxBudget, maxBudget},
		{u.MaxVolumeGB, maxVolumeGB},
		{u.AlertThreshold, alert},
		{u.VolumeAlertThreshold, volumeAlert},
	} {
		if f.from != nil {
			*f.to = *f.from
		}
	}
}

// alertsPast reports whether amount, of a limit, is past an alert threshold,
// a fraction of it: over threshold × limit, as overLimit judges it (#3066).
// A threshold of 0 is no threshold alert, for every budget (#1609): it meant
// "never" for the global ceiling and "on any usage" for a project's cost and
// volume and the budget periods. Nor is a limit of 0, which is none. Being
// over the limit alerts apart.
func alertsPast(amount, limit, threshold float64) bool {
	return threshold > 0 && limitSet(limit) && overLimit(amount, threshold*limit)
}

// overLimit reports whether amount, a sum or a projection worked in
// floating point, is over limit, a budget or a quota, by more than its last
// bits: by more than a billionth of limit, and always when by more than a
// millionth of a dollar or a GB, the precision a refusal gives its amounts.
// It is config.ProjectionExceeds, which the forecasts are judged on (#2556's
// review). An amount equal to its limit isn't over it.
//
// #3066: the gates, the texts that explain a refusal, and the statuses the
// alerts are raised on compared their sums exactly, so 0.1 + 0.2, at run
// time 0.30000000000000004, was refused as over a budget of 0.3.
//
// The #3078 review: an amount that isn't a finite number, or a limit that is
// NaN, can't be judged, and is over, erring safe: a NaN compares false, so
// "x <= limit admits" refused it, and the tolerance alone admitted it. A
// refusal says it can't be judged (unjudgedText).
func overLimit(amount, limit float64) bool {
	return !finiteAmount(amount) || math.IsNaN(limit) || config.ProjectionExceeds(amount, limit)
}

// limitSet reports whether limit is a limit, where 0, or less, is none
// (#1030): a NaN is one, which every amount is over (overLimit), though no
// budget can store one (validateBudgetLimits), so it fails closed (the
// #3078 review).
func limitSet(limit float64) bool {
	return !(limit <= 0)
}

// finiteAmount reports whether v is a finite number: neither NaN nor ±Inf.
func finiteAmount(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// unjudgedText is a refusal's text when what it judges, amount, the amount
// named, against limit, the limit named, in unit, isn't a finite number
// (the #3078 review): kind can't be judged, so the upload is refused, as
// overLimit judges it, with no overage, which it has none of.
func unjudgedText(kind, amountName, limitName string, amount, limit float64, unit string) string {
	return fmt.Sprintf("%s can't be judged: %s is %s %s, and %s is %s %s; an amount that isn't a finite number can't "+
		"be compared with a limit, so the upload is refused, erring safe. Something the gate sums, a record, a price "+
		"or an upload in flight, isn't a finite number, which no release of CargoShip means to give: `cargoship "+
		"budget status` shows the totals it sums, and %s takes a report of it", kind, amountName, smallAmount(amount),
		unit, limitName, smallAmount(limit), unit, "https://github.com/scttfrdmn/cargoship/issues")
}

// validateBudgetLimits checks a budget's limits: each is finite, maxima are 0
// (unlimited) or positive, and alert thresholds are fractions. #1609: NaN and
// ±Inf got through, to fail when the store was written ("json: unsupported
// value"), and a NaN threshold was kept in memory all the same.
func validateBudgetLimits(maxBudget, maxVolumeGB, costAlertThreshold, volumeAlertThreshold float64) error {
	for _, f := range []struct {
		name string
		v    float64
	}{
		{"max budget", maxBudget},
		{"max volume", maxVolumeGB},
	} {
		if math.IsNaN(f.v) || math.IsInf(f.v, 0) {
			return fmt.Errorf("%s must be finite (use 0 for unlimited), got %v", f.name, f.v)
		}
	}
	if maxBudget < 0 {
		return fmt.Errorf("max budget cannot be negative (use 0 for unlimited)")
	}
	if maxVolumeGB < 0 {
		return fmt.Errorf("max volume cannot be negative (use 0 for unlimited)")
	}
	if math.IsNaN(costAlertThreshold) || costAlertThreshold < 0 || costAlertThreshold > 1 {
		return fmt.Errorf("cost alert threshold must be a fraction from 0.0 to 1.0 (0 is no threshold alert), got %v", costAlertThreshold)
	}
	if math.IsNaN(volumeAlertThreshold) || volumeAlertThreshold < 0 || volumeAlertThreshold > 1 {
		return fmt.Errorf("volume alert threshold must be a fraction from 0.0 to 1.0 (0 is no threshold alert), got %v", volumeAlertThreshold)
	}
	return nil
}

// SetProjectBudget creates or updates a project budget, setting all four of its
// limits. Its other fields, such as the description, are kept.
func (m *Manager) SetProjectBudget(projectID string, maxBudget float64, maxVolumeGB float64, costAlertThreshold float64, volumeAlertThreshold float64) error {
	_, err := m.UpdateProjectBudget(projectID, BudgetLimitsUpdate{
		MaxBudget:            &maxBudget,
		MaxVolumeGB:          &maxVolumeGB,
		AlertThreshold:       &costAlertThreshold,
		VolumeAlertThreshold: &volumeAlertThreshold,
	})
	return err
}

// UpdateProjectBudget applies u to projectID's budget, creating the budget if
// it doesn't exist, persists it, and returns it. Only the limits u sets change;
// the others, and the budget's other fields, keep their values (#1307).
func (m *Manager) UpdateProjectBudget(projectID string, u BudgetLimitsUpdate) (config.ProjectBudget, error) {
	if projectID == "" {
		return config.ProjectBudget{}, fmt.Errorf("project ID cannot be empty")
	}
	// The project ID becomes part of an S3 object key when using the S3-backed
	// store (#246); reject separators and control characters so it can't inject
	// a key prefix or a malformed key.
	if err := validateProjectID(projectID); err != nil {
		return config.ProjectBudget{}, err
	}

	b, exists := m.config.ProjectBudgets[projectID]
	if !exists {
		b = config.ProjectBudget{
			AlertThreshold:       DefaultCostAlertThreshold,
			VolumeAlertThreshold: DefaultVolumeAlertThreshold,
		}
	}
	b.ProjectID = projectID
	u.apply(&b.MaxBudget, &b.MaxVolumeGB, &b.AlertThreshold, &b.VolumeAlertThreshold)
	switch {
	case u.Window != nil:
		b.BudgetPeriod = u.Window.replacing(b.BudgetPeriod)
	case !exists:
		b.BudgetPeriod = monthlyPeriod()
	}
	b.BudgetPeriod = withCostLimit(b.BudgetPeriod, b.MaxBudget)
	if err := validateBudgetLimits(b.MaxBudget, b.MaxVolumeGB, b.AlertThreshold, b.VolumeAlertThreshold); err != nil {
		return config.ProjectBudget{}, err
	}

	if m.config.ProjectBudgets == nil {
		m.config.ProjectBudgets = make(map[string]config.ProjectBudget)
	}
	m.config.ProjectBudgets[projectID] = b

	// Persist so the budget survives across CLI invocations (#241), carrying the
	// recorded ledger through untouched so a limits update can't clobber it (#246).
	if err := m.saveState(); err != nil {
		return config.ProjectBudget{}, fmt.Errorf("persist project budget: %w", err)
	}

	m.logger.Info("Project budget updated",
		"project_id", projectID,
		"max_budget", b.MaxBudget,
		"max_volume_gb", b.MaxVolumeGB,
		"cost_alert_threshold", b.AlertThreshold,
		"volume_alert_threshold", b.VolumeAlertThreshold,
		"period", periodName(b.BudgetPeriod))

	return b, nil
}

// periodName is p's type, as a log gives it: the --period name budget set
// takes, so a fixed window, stored as custom, is fixed (#2331); lifetime for
// none.
func periodName(p *config.BudgetPeriod) string {
	switch {
	case p == nil:
		return string(WindowLifetime)
	case p.Type == config.BudgetPeriodCustom:
		return string(WindowFixed)
	}
	return string(p.Type)
}

// DeleteProjectBudget removes a project budget
func (m *Manager) DeleteProjectBudget(projectID string) error {
	if projectID == "" {
		return fmt.Errorf("project ID cannot be empty")
	}

	if _, exists := m.config.ProjectBudgets[projectID]; !exists {
		return fmt.Errorf("no budget found for project: %s", projectID)
	}

	delete(m.config.ProjectBudgets, projectID)

	// Persist the removal (#241), preserving the recorded ledger (#246).
	if err := m.saveState(); err != nil {
		return fmt.Errorf("persist project budget removal: %w", err)
	}

	m.logger.Info("Project budget deleted", "project_id", projectID)
	return nil
}

// RemoveProjectBudget is an alias for DeleteProjectBudget for CLI compatibility
func (m *Manager) RemoveProjectBudget(projectID string) error {
	return m.DeleteProjectBudget(projectID)
}

// SetGlobalBudget creates or updates the persisted org/team-wide budget ceiling
// (#246 Phase B PR2), setting all four of its limits. It caps aggregate
// spend/volume across ALL projects and is enforced in addition to any
// per-project cap. maxBudget/maxVolumeGB of 0 mean unlimited for that
// dimension.
func (m *Manager) SetGlobalBudget(maxBudget, maxVolumeGB, costAlertThreshold, volumeAlertThreshold float64) error {
	_, err := m.UpdateGlobalBudget(BudgetLimitsUpdate{
		MaxBudget:            &maxBudget,
		MaxVolumeGB:          &maxVolumeGB,
		AlertThreshold:       &costAlertThreshold,
		VolumeAlertThreshold: &volumeAlertThreshold,
	})
	return err
}

// ErrGlobalWindowUnsaved reports a global budget's window that can't be
// written because the accrual ledger, which holds it (global_period), can't
// be used: nothing was saved (#1474's delta 5).
var ErrGlobalWindowUnsaved = errors.New("the global budget's window is kept in the accrual ledger, which can't be written now, so nothing was saved")

// GlobalWindowError is an UpdateGlobalBudget whose limits were saved but
// whose window wasn't (#1474's delta 5): the limits are written first, to
// global.json, and then the window, to the accrual ledger. Until the window
// is written the budget's window is the one the ledger holds: lifetime when
// it holds none.
type GlobalWindowError struct {
	// Budget is the global budget as saved.
	Budget config.GlobalBudget
	// Window is the window that wasn't saved.
	Window WindowSpec
	// Err is why.
	Err error
}

// Error says what was saved, and what wasn't.
func (e *GlobalWindowError) Error() string {
	return fmt.Sprintf("the global budget's limits were saved, but its window (%s) wasn't: %v", e.Window, e.Err)
}

// Unwrap is why the window wasn't saved.
func (e *GlobalWindowError) Unwrap() error { return e.Err }

// UpdateGlobalBudget applies u to the org/team-wide budget ceiling, creating it
// if none is set, persists it, and returns it. Only the limits u sets change;
// the others, and the description, keep their values (#1307).
//
// Its window (#1474) is the accrual ledger's global_period, not global.json's
// (R2). u.Window sets it; without it a new budget gets the calendar month
// (P2) and one that exists keeps its own. The limits are saved first and the
// window then, so a window that can't be saved leaves a budget whose window
// is the one it had, and the error is a *GlobalWindowError. With u.Window
// and a ledger that can't be used, nothing is saved
// (ErrGlobalWindowUnsaved); a new budget without it is saved with no window,
// which is lifetime (the ledger's warning says why), and errs high.
func (m *Manager) UpdateGlobalBudget(u BudgetLimitsUpdate) (config.GlobalBudget, error) {
	g := config.GlobalBudget{
		AlertThreshold:       DefaultCostAlertThreshold,
		VolumeAlertThreshold: DefaultVolumeAlertThreshold,
	}
	created := m.config.GlobalBudget == nil
	if !created {
		g = *m.config.GlobalBudget
	}
	u.apply(&g.MaxBudget, &g.MaxVolumeGB, &g.AlertThreshold, &g.VolumeAlertThreshold)
	if err := validateBudgetLimits(g.MaxBudget, g.MaxVolumeGB, g.AlertThreshold, g.VolumeAlertThreshold); err != nil {
		return config.GlobalBudget{}, err
	}
	book := m.accrualBook()
	unusable := book.usable()
	if u.Window != nil && unusable != nil {
		return config.GlobalBudget{}, fmt.Errorf("%w: %w", ErrGlobalWindowUnsaved, unusable)
	}

	m.config.GlobalBudget = &g
	// A global_period with no global budget is ignored, so a new budget's
	// window replaces whatever one is there.
	spec := u.Window
	if spec == nil && created && unusable == nil {
		spec = &WindowSpec{Type: WindowMonthly}
	}
	// #3096 review, rounds 1 and 2: the limits' save and the window's, which
	// depends on it, are one operation's. With a window to save, the limits'
	// keeps trying for mergeSaveFirstBudget, and the window's then for
	// mergeSaveThenBudget of its own.
	op := m.saveOp()
	limits := op.deadline(mergeSaveBudget)
	if spec != nil {
		limits = op.deadline(mergeSaveFirstBudget)
	}
	if _, err := m.saveLedgerWithin(limits); err != nil {
		return config.GlobalBudget{}, fmt.Errorf("persist global budget: %w", err)
	}

	m.logger.Info("Global budget updated",
		"max_budget", g.MaxBudget,
		"max_volume_gb", g.MaxVolumeGB,
		"cost_alert_threshold", g.AlertThreshold,
		"volume_alert_threshold", g.VolumeAlertThreshold)

	if spec == nil {
		return g, nil
	}
	if err := book.setGlobalPeriod(spec.budgetPeriod(), op.deadline(mergeSaveThenBudget)); err != nil {
		return g, &GlobalWindowError{Budget: g, Window: *spec, Err: err}
	}
	m.logger.Info("Global budget window set", "period", spec.String())
	return g, nil
}

// GetGlobalTeamBudgetStatus returns the status of the persisted global/team
// budget ceiling (#246 PR2) — aggregate spend/volume across all projects
// against the GlobalBudget caps. Distinct from GetGlobalBudgetStatus, which
// reports the legacy BudgetPeriods-based global status. Returns a status with
// zero maxima when no global budget is set.
func (m *Manager) GetGlobalTeamBudgetStatus() *BudgetStatus {
	status := &BudgetStatus{
		BudgetType:          "global",
		Currency:            m.config.Pricing.Currency,
		CurrentSpend:        m.totalSpend(),
		CurrentSpendListNet: m.reporter.TotalAmount(),
	}
	gb := m.config.GlobalBudget
	if gb == nil {
		return status
	}
	status.Window, status.WindowAccrued = m.accrualBook().windowOf(nil, "", true)
	status.MaxBudget = gb.MaxBudget
	status.AlertThreshold = gb.AlertThreshold
	if limitSet(gb.MaxBudget) {
		status.BudgetRemaining = gb.MaxBudget - status.CurrentSpend
		status.BudgetUsed = status.CurrentSpend / gb.MaxBudget
		status.OverBudget = overLimit(status.CurrentSpend, gb.MaxBudget) // #3066
		// #1609: past the threshold, as a project's alert (projectBudgetStatusAt)
		// and the budgets guide have it. It was >=, so at the threshold the
		// global budget alerted and a project didn't.
		status.AlertTriggered = alertsPast(status.CurrentSpend, gb.MaxBudget, gb.AlertThreshold)
	}
	// #1079: the volume ceiling too, which checkGlobalVolumeCeiling enforces
	// but the status (and so the global alert) never reported.
	status.MaxVolumeGB = gb.MaxVolumeGB
	status.VolumeAlertThreshold = gb.VolumeAlertThreshold
	if limitSet(gb.MaxVolumeGB) {
		status.CurrentVolumeGB = m.totalVolumeGB()
		status.VolumeRemaining = gb.MaxVolumeGB - status.CurrentVolumeGB
		status.VolumeUsed = status.CurrentVolumeGB / gb.MaxVolumeGB
		status.OverVolume = overLimit(status.CurrentVolumeGB, gb.MaxVolumeGB) // #3066
		status.VolumeAlertTriggered = alertsPast(status.CurrentVolumeGB, gb.MaxVolumeGB, gb.VolumeAlertThreshold)
	}
	return status
}

// totalSpend returns the aggregate recorded cost across all projects (and
// un-projected records), carried-forward totals included (#1275) — the basis
// for the global/team ceiling.
func (m *Manager) totalSpend() float64 {
	return m.reporter.TotalCosts()
}

// totalVolumeGB returns the aggregate recorded volume across all projects,
// carried-forward totals included (#1275).
func (m *Manager) totalVolumeGB() float64 {
	return m.reporter.TotalVolumeGB()
}

// checkGlobalBudgetCeiling enforces the persisted GlobalBudget cost ceiling
// across all projects (#246 PR2). Returns a BudgetExceededError when the
// additional cost would push aggregate spend over the ceiling.
func (m *Manager) checkGlobalBudgetCeiling(additionalCost float64) error {
	gb := m.config.GlobalBudget
	if gb == nil || gb.MaxBudget <= 0 {
		return nil // no global cost ceiling set
	}
	current := m.totalSpend()
	projected := current + additionalCost
	if overLimit(projected, gb.MaxBudget) { // #3066
		return &BudgetExceededError{
			BudgetType:     "global",
			MaxBudget:      gb.MaxBudget,
			CurrentSpend:   current,
			AdditionalCost: additionalCost,
			ProjectedSpend: projected,
			Overage:        projected - gb.MaxBudget,
			Currency:       m.config.Pricing.Currency,
		}
	}
	return nil
}

// checkGlobalVolumeCeiling enforces the persisted GlobalBudget volume ceiling
// across all projects (#246 PR2), with in, the uploads in flight, counted
// (#2947).
func (m *Manager) checkGlobalVolumeCeiling(in volumeInFlight, additionalGB float64) error {
	gb := m.config.GlobalBudget
	if gb == nil || gb.MaxVolumeGB <= 0 {
		return nil // no global volume ceiling set
	}
	return in.exceeded("", "global", gb.MaxVolumeGB, m.totalVolumeGB(), additionalGB)
}
