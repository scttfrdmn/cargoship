package cost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestCheckBudgetStatus_Global pins #1079: CheckBudgetStatus(ctx, "") called
// GetProjectBudgetStatus(""), which always errors for an empty project, so the
// global budget alert (the legacy monthly budget's, and MonitorAllBudgets')
// could never be sent.
func TestCheckBudgetStatus_Global(t *testing.T) {
	ctx := context.Background()
	const tb = int64(1024 * 1024 * 1024 * 1024)
	spend := func(t *testing.T, m *Manager, project string, bytes int64) {
		t.Helper()
		require.NoError(t, m.GetReporter().RecordArchivalCost(ctx, "f", bytes, 0, config.StorageClassStandard, "us-east-1", "job", project, nil))
	}

	t.Run("legacy monthly budget over", func(t *testing.T) {
		t.Setenv(budgetStoreEnvOverride, filepath.Join(t.TempDir(), "budgets.json"))
		m, err := NewManager(&config.CostControlConfig{MaxMonthlyBudget: 10, AlertThreshold: 0.8}, aws.Config{}, nil)
		require.NoError(t, err)
		spend(t, m, "", 2*tb) // ~$47 at STANDARD
		alert, err := m.CheckBudgetStatus(ctx, "")
		require.NoError(t, err)
		require.NotNil(t, alert)
		assert.True(t, alert.IsGlobal)
		assert.Empty(t, alert.ProjectID)
		assert.Equal(t, AlertTypeCostOverBudget, alert.Type)
		assert.Equal(t, 10.0, alert.MaxBudget)
		assert.NotContains(t, alert.Description, "Project ")
	})

	t.Run("team ceiling volume over", func(t *testing.T) {
		t.Setenv(budgetStoreEnvOverride, filepath.Join(t.TempDir(), "budgets.json"))
		m, err := NewManager(&config.CostControlConfig{
			GlobalBudget: &config.GlobalBudget{MaxVolumeGB: 100, VolumeAlertThreshold: 0.75},
		}, aws.Config{}, nil)
		require.NoError(t, err)
		spend(t, m, "p1", tb/2) // 512 GB across projects
		alert, err := m.CheckBudgetStatus(ctx, "")
		require.NoError(t, err)
		require.NotNil(t, alert)
		assert.True(t, alert.IsGlobal)
		assert.Equal(t, AlertTypeVolumeOverQuota, alert.Type)
		assert.Equal(t, 100.0, alert.MaxVolumeGB)
		assert.InDelta(t, 512.0, alert.CurrentVolumeGB, 1e-6)
	})

	t.Run("team ceiling cost threshold", func(t *testing.T) {
		t.Setenv(budgetStoreEnvOverride, filepath.Join(t.TempDir(), "budgets.json"))
		m, err := NewManager(&config.CostControlConfig{
			GlobalBudget: &config.GlobalBudget{MaxBudget: 50, AlertThreshold: 0.8},
		}, aws.Config{}, nil)
		require.NoError(t, err)
		spend(t, m, "p1", 2*tb) // ~$47: over 80% of $50, under $50
		alert, err := m.CheckBudgetStatus(ctx, "")
		require.NoError(t, err)
		require.NotNil(t, alert)
		assert.Equal(t, AlertTypeCostThreshold, alert.Type)
	})

	t.Run("no global budget", func(t *testing.T) {
		t.Setenv(budgetStoreEnvOverride, filepath.Join(t.TempDir(), "budgets.json"))
		m, err := NewManager(&config.CostControlConfig{}, aws.Config{}, nil)
		require.NoError(t, err)
		spend(t, m, "", 2*tb)
		alert, err := m.CheckBudgetStatus(ctx, "")
		require.NoError(t, err, "no global budget is no alert, not an error")
		assert.Nil(t, alert)
	})

	t.Run("under every global budget", func(t *testing.T) {
		t.Setenv(budgetStoreEnvOverride, filepath.Join(t.TempDir(), "budgets.json"))
		m, err := NewManager(&config.CostControlConfig{
			MaxMonthlyBudget: 1000, AlertThreshold: 0.8,
			GlobalBudget: &config.GlobalBudget{MaxBudget: 1000, MaxVolumeGB: 10000, AlertThreshold: 0.8, VolumeAlertThreshold: 0.75},
		}, aws.Config{}, nil)
		require.NoError(t, err)
		spend(t, m, "p1", tb/1024) // 1 GB
		alert, err := m.CheckBudgetStatus(ctx, "")
		require.NoError(t, err)
		assert.Nil(t, alert)
	})

	t.Run("a project still needs a budget", func(t *testing.T) {
		t.Setenv(budgetStoreEnvOverride, filepath.Join(t.TempDir(), "budgets.json"))
		m, err := NewManager(&config.CostControlConfig{}, aws.Config{}, nil)
		require.NoError(t, err)
		_, err = m.CheckBudgetStatus(ctx, "nope")
		assert.Error(t, err)
	})
}

// TestCheckAndNotifyBudgetStatus_GlobalReachesTheNotifier: the global alert is
// now delivered; a nil notifier is not a panic.
func TestCheckAndNotifyBudgetStatus_GlobalReachesTheNotifier(t *testing.T) {
	isolateBudgetStore(t)
	ctx := context.Background()
	var got []BudgetAlert
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a BudgetAlert
		if err := json.NewDecoder(r.Body).Decode(&a); err == nil {
			got = append(got, a)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	notifier := NewBudgetAlertNotifier(&BudgetAlertConfig{Enabled: true, WebhookEnabled: true, WebhookURL: server.URL,
		WebhookTimeout: 10 * time.Second, SendGlobalAlerts: true}, aws.Config{})

	t.Setenv(budgetStoreEnvOverride, filepath.Join(t.TempDir(), "budgets.json"))
	m, err := NewManager(&config.CostControlConfig{MaxMonthlyBudget: 10, AlertThreshold: 0.8}, aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.GetReporter().RecordArchivalCost(ctx, "f", 2*1024*1024*1024*1024, 0, config.StorageClassStandard, "us-east-1", "job", "", nil))

	require.NoError(t, m.CheckAndNotifyBudgetStatus(ctx, "", notifier))
	require.Len(t, got, 1, "the global alert must be sent")
	assert.True(t, got[0].IsGlobal)
	assert.Equal(t, AlertTypeCostOverBudget, got[0].Type)

	assert.NoError(t, m.CheckAndNotifyBudgetStatus(ctx, "", nil), "no notifier: nothing to send")
}
