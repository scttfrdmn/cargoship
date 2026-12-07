package cost

import (
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

func ptr(v float64) *float64 { return &v }

// TestUpdateBudget_Partial pins #1307 in the manager: an update changes only
// the limits it sets, a new budget takes the defaults, the result survives a
// reload, and a merged result that fails validation is refused unsaved.
func TestUpdateBudget_Partial(t *testing.T) {
	t.Setenv(budgetStoreEnvOverride, filepath.Join(t.TempDir(), "budgets.json"))

	mgr, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)

	b, err := mgr.UpdateProjectBudget("p1", BudgetLimitsUpdate{MaxVolumeGB: ptr(50)})
	require.NoError(t, err)
	// #1474: a new budget's window is the month (P2).
	assert.Equal(t, config.ProjectBudget{ProjectID: "p1", MaxVolumeGB: 50, BudgetPeriod: monthlyPeriod(),
		AlertThreshold: DefaultCostAlertThreshold, VolumeAlertThreshold: DefaultVolumeAlertThreshold}, b)

	b, err = mgr.UpdateProjectBudget("p1", BudgetLimitsUpdate{MaxBudget: ptr(10), VolumeAlertThreshold: ptr(0.5)})
	require.NoError(t, err)
	assert.Equal(t, config.ProjectBudget{ProjectID: "p1", MaxBudget: 10, MaxVolumeGB: 50, BudgetPeriod: withCostLimit(monthlyPeriod(), 10),
		AlertThreshold: DefaultCostAlertThreshold, VolumeAlertThreshold: 0.5}, b)

	_, err = mgr.UpdateProjectBudget("p1", BudgetLimitsUpdate{AlertThreshold: ptr(2)})
	require.ErrorContains(t, err, "cost alert threshold")
	_, err = mgr.UpdateProjectBudget("", BudgetLimitsUpdate{})
	require.ErrorContains(t, err, "project ID cannot be empty")

	g, err := mgr.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: ptr(1000)})
	require.NoError(t, err)
	assert.Equal(t, config.GlobalBudget{MaxBudget: 1000,
		AlertThreshold: DefaultCostAlertThreshold, VolumeAlertThreshold: DefaultVolumeAlertThreshold}, g)
	g, err = mgr.UpdateGlobalBudget(BudgetLimitsUpdate{MaxVolumeGB: ptr(70), AlertThreshold: ptr(0.6)})
	require.NoError(t, err)
	assert.Equal(t, config.GlobalBudget{MaxBudget: 1000, MaxVolumeGB: 70,
		AlertThreshold: 0.6, VolumeAlertThreshold: DefaultVolumeAlertThreshold}, g)
	_, err = mgr.UpdateGlobalBudget(BudgetLimitsUpdate{MaxVolumeGB: ptr(-1)})
	require.ErrorContains(t, err, "max volume cannot be negative")

	reloaded, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	assert.Equal(t, b, reloaded.config.ProjectBudgets["p1"])
	require.NotNil(t, reloaded.config.GlobalBudget)
	assert.Equal(t, g, *reloaded.config.GlobalBudget)
}
