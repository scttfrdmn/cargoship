package cost

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testutil"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// alertKinds is the type and severity of each alert, in order.
func alertKinds(alerts []*BudgetAlert) []string {
	out := make([]string, 0, len(alerts))
	for _, a := range alerts {
		out = append(out, string(a.Type)+"/"+string(a.Severity))
	}
	return out
}

// TestCheckBudgetAlerts_CostAndVolumeBoth pins #1606: budgetAlertForStatus
// returned the cost alert before it looked at volume, so a project at 85% of
// its cost budget and 500% of its volume quota alerted only as a cost_threshold
// warning, and the volume_over_quota critical was never raised. Each ordering
// of a cost and a volume state now raises both, the most severe first, and
// CheckBudgetStatus returns the most severe.
func TestCheckBudgetAlerts_CostAndVolumeBoth(t *testing.T) {
	cases := []struct {
		name         string
		cost, sizeGB float64
		want         []string
	}{
		{"cost warning, volume critical", 8.5, 5,
			[]string{"volume_over_quota/critical", "cost_threshold/warning"}},
		{"cost critical, volume warning", 50, 0.9,
			[]string{"cost_over_budget/critical", "volume_threshold/warning"}},
		{"both critical: cost first", 50, 5,
			[]string{"cost_over_budget/critical", "volume_over_quota/critical"}},
		{"both warnings: cost first", 8.5, 0.9,
			[]string{"cost_threshold/warning", "volume_threshold/warning"}},
		{"volume only", 1, 5,
			[]string{"volume_over_quota/critical"}},
		{"cost only", 50, 0.1,
			[]string{"cost_over_budget/critical"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateBudgetStore(t)
			m, err := NewManager(&config.CostControlConfig{}, aws.Config{}, nil)
			require.NoError(t, err)
			require.NoError(t, m.SetProjectBudget("p", 10, 1, 0.8, 0.75))
			// A history long enough that the projections don't fire.
			m.GetReporter().RecordCost(CostRecord{Timestamp: time.Now().AddDate(0, -6, 0), Operation: "upload", Service: "s3", ProjectID: "p"})
			m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", ProjectID: "p", Cost: tc.cost, SizeGB: tc.sizeGB})

			alerts, err := m.CheckBudgetAlerts(context.Background(), "p")
			require.NoError(t, err)
			assert.Equal(t, tc.want, alertKinds(alerts))

			alert, err := m.CheckBudgetStatus(context.Background(), "p")
			require.NoError(t, err)
			require.NotNil(t, alert)
			assert.Equal(t, tc.want[0], alertKinds([]*BudgetAlert{alert})[0], "CheckBudgetStatus returns the most severe")
		})
	}
}

// TestCheckBudgetAlerts_GlobalMostSevereFirst: the global budgets are the
// team ceiling, then the legacy monthly budget. A warning on the first hid a
// critical on the second, as within one budget (#1606).
func TestCheckBudgetAlerts_GlobalMostSevereFirst(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(&config.CostControlConfig{
		MaxMonthlyBudget: 10, AlertThreshold: 0.8,
		GlobalBudget: &config.GlobalBudget{MaxBudget: 100, AlertThreshold: 0.1},
	}, aws.Config{}, nil)
	require.NoError(t, err)
	m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", Cost: 20})

	alert, err := m.CheckBudgetStatus(context.Background(), "")
	require.NoError(t, err)
	require.NotNil(t, alert)
	assert.Equal(t, AlertTypeCostOverBudget, alert.Type, "the legacy monthly budget is over: that critical comes first")
	assert.Equal(t, 10.0, alert.MaxBudget)

	alerts, err := m.CheckBudgetAlerts(context.Background(), "")
	require.NoError(t, err)
	assert.Equal(t, []string{"cost_over_budget/critical", "cost_threshold/warning"}, alertKinds(alerts))
}

// TestMonitorBudgets_SendsTheVolumeCritical: a monitor pass sends #1606's
// project the volume critical, and then the cost warning, which has a
// cooldown of its own (#1605).
func TestMonitorBudgets_SendsTheVolumeCritical(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)

	m := staleWriterWebhookManager(t, srv.URL, 24*time.Hour)
	require.NoError(t, m.SetProjectBudget("p", 10, 1, 0.8, 0.75))
	m.GetReporter().RecordCost(CostRecord{Timestamp: time.Now().AddDate(0, -6, 0), Operation: "upload", Service: "s3", ProjectID: "p"})
	m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", ProjectID: "p", Cost: 8.5, SizeGB: 5})
	require.NoError(t, m.MonitorBudgets(context.Background()))

	got := log.types()
	require.NotEmpty(t, got)
	assert.Equal(t, AlertTypeVolumeOverQuota, got[0], "the critical is sent first")
	assert.Equal(t, []BudgetAlertType{AlertTypeVolumeOverQuota, AlertTypeCostThreshold}, got)
}
