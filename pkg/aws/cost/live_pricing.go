package cost

import (
	"fmt"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// LivePricingRequiredError is the budget gate refusing to enforce a cost budget
// on prices from CargoShip's fallback table, because
// cost_control.require_live_pricing is set (#1391).
type LivePricingRequiredError struct {
	ProjectID string
	// Fallbacks are the prices that came from the table; none when the
	// estimate itself failed (Err).
	Fallbacks []pricingfallback.Fallback
	// Err is the estimate's error, when there is no estimate to check.
	Err error
}

// Error says which prices came from the table, and why.
func (e *LivePricingRequiredError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("cost_control.require_live_pricing is set, and the budget check's cost estimate failed: %v", e.Err)
	}
	parts := make([]string, 0, len(e.Fallbacks))
	for _, f := range e.Fallbacks {
		parts = append(parts, f.Describe())
	}
	return fmt.Sprintf("cost_control.require_live_pricing is set, and the budget check would take these prices from CargoShip's built-in table (verified %s) rather than the AWS Price List: %s",
		pricingfallback.VerifiedOn, strings.Join(parts, "; "))
}

// Unwrap returns the estimate's error, if any.
func (e *LivePricingRequiredError) Unwrap() error { return e.Err }

// RequiresLivePricing reports whether cost_control.require_live_pricing is set
// and a cost budget applies to projectID (its own, the global ceiling, a budget
// period or the legacy monthly budget). Only then does the gate refuse to
// price from the table: with no cost budget, there is nothing to enforce.
func (m *Manager) RequiresLivePricing(projectID string) bool {
	return m.config.RequireLivePricing && m.costBudgetApplies(projectID)
}

// costBudgetApplies reports whether any cost limit applies to projectID, as
// CheckProjectBudget enforces them. A limit of 0 is unlimited (#1030).
func (m *Manager) costBudgetApplies(projectID string) bool {
	if pb, ok := m.config.ProjectBudgets[projectID]; ok && pb.MaxBudget > 0 {
		return true
	}
	if gb := m.config.GlobalBudget; gb != nil && gb.MaxBudget > 0 {
		return true
	}
	if n := len(m.config.BudgetPeriods); n > 0 {
		i := m.config.ActiveBudgetPeriodIndex
		if i < 0 || i >= n {
			i = 0
		}
		return m.config.BudgetPeriods[i].MaxBudget > 0
	}
	return m.config.MaxMonthlyBudget > 0
}

// CheckLivePricing returns a *LivePricingRequiredError when
// RequiresLivePricing(projectID) and est priced anything from the fallback
// table, so a budget is never enforced on a stale or unverified price the
// user said not to trust. estErr is the estimate's error: with
// require_live_pricing the gate fails closed on it rather than open.
func (m *Manager) CheckLivePricing(projectID string, est *CostEstimate, estErr error) error {
	if !m.RequiresLivePricing(projectID) {
		return nil
	}
	if estErr != nil || est == nil {
		if estErr == nil {
			estErr = fmt.Errorf("no cost estimate")
		}
		return &LivePricingRequiredError{ProjectID: projectID, Err: estErr}
	}
	// A price CargoShip never reads live (the INTELLIGENT_TIERING monitoring
	// fee) isn't refused: no Price List could make it live, so it would refuse
	// every such upload.
	var stale []pricingfallback.Fallback
	for _, f := range est.Fallbacks {
		if f.Reason != pricingfallback.ReasonNotRead {
			stale = append(stale, f)
		}
	}
	if len(stale) == 0 {
		return nil
	}
	return &LivePricingRequiredError{ProjectID: projectID, Fallbacks: stale}
}
