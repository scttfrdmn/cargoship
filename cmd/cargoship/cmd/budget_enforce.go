package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// loadBudgetGate loads the cost manager the pre-write budget gate enforces
// (#1078). upload and ghostship run used to drop a load error and write anyway,
// so a budget store that exists but can't be read (corrupt, unreadable,
// unreachable) meant no budget was enforced, silently. Now that is an error
// naming --ignore-budget; action says what is refused ("upload", "run").
//
// With no budget store at all there is no budget to enforce, so a load failure
// only warns on warn and returns a nil manager (enforceBudgetCaps is then a no-op).
func loadBudgetGate(ctx context.Context, warn io.Writer, action string) (*cost.Manager, error) {
	mgr, err := loadCostManager(ctx)
	if err == nil {
		return mgr, nil
	}
	if errors.Is(err, cost.ErrBudgetStoreCorrupt) || cost.StoreExists(budgetStoreSpec("", cargoconfig.DefaultAWSConfig())) {
		return nil, fmt.Errorf("refusing to %s: budgets can't be enforced because the budget store could not be loaded: %w "+
			"(repair the store, or pass --ignore-budget to %s without the budget check)", action, err, action)
	}
	_, _ = fmt.Fprintf(warn, "⚠️  budget check skipped: there is no budget store, and the cost manager could not load: %v\n", err)
	return nil, nil
}

// enforceBudgetCaps is the pre-write cost/volume gate (#629): it refuses an upload or
// sync cycle that would exceed a configured volume quota or cost budget for projectID,
// returning the typed *cost.VolumeQuotaExceededError / *cost.BudgetExceededError so the
// caller can abort BEFORE any bytes move.
//
// It is a no-op when mgr is nil or no cap is configured for projectID (the check
// functions fall through to the global cap, then to "allow"). The volume quota is
// enforced exactly; the $ budget is best-effort — if the cost estimate fails (e.g. a
// pricing lookup is unavailable) it fails OPEN rather than blocking a backup, since
// volume is the exact gate.
func enforceBudgetCaps(ctx context.Context, mgr *cost.Manager, projectID string, sizeGB float64, sc cargoconfig.StorageClass, region string) error {
	if mgr == nil {
		return nil
	}
	if err := mgr.CheckProjectVolumeQuota(projectID, sizeGB); err != nil {
		return err
	}
	if est, err := mgr.EstimateOperationCost(ctx, "upload", sizeGB, sc, region); err == nil && est != nil {
		if berr := mgr.CheckProjectBudget(projectID, est.TotalCost); berr != nil {
			return berr
		}
	}
	return nil
}
