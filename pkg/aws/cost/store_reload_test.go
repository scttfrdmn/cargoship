package cost

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testutil"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #1441: a long-lived Manager (ghostship run, fleet monitor) re-reads the
// budget store, so it sees the budgets and spend other processes saved after
// it loaded.

// webhookCounter is an alert webhook that counts deliveries. Its URL is a
// secret the store never holds (#630), so every process reads it from the
// environment, as a real fleet's would.
func webhookCounter(t *testing.T) (*httptest.Server, *int32) {
	t.Helper()
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&n, 1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	t.Setenv(envWebhookURL, srv.URL)
	return srv, &n
}

// webhookAlerts is an enabled alert config that delivers to url.
func webhookAlerts(url string) *BudgetAlertConfig {
	return &BudgetAlertConfig{
		Enabled:           true,
		WebhookEnabled:    true,
		WebhookURL:        url,
		WebhookTimeout:    5 * time.Second,
		CooldownPeriod:    time.Hour,
		SendProjectAlerts: true,
		SendGlobalAlerts:  true,
	}
}

// spendGiB is the GiB that cost about usd at the fallback STANDARD rate.
func spendGiB(usd float64) int64 {
	return int64(usd / 0.023 * float64(gib))
}

// TestMonitorBudgets_SeesSpendRecordedByAnotherProcess: the monitor loaded a $1
// budget with no spend; another process then records $0.95 against it. The
// monitor's next pass must alert. It saw $0.00 and stayed silent.
func TestMonitorBudgets_SeesSpendRecordedByAnotherProcess(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	ctx := context.Background()
	srv, alerts := webhookCounter(t)

	admin, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, admin.SetProjectBudget("w1", 1, 0, 0.8, 0.8))
	require.NoError(t, admin.UpdateAlertConfig(webhookAlerts(srv.URL)))

	monitor, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, monitor.MonitorBudgets(ctx))
	require.Zero(t, atomic.LoadInt32(alerts), "no spend yet, so no alert")

	agent, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, agent.RecordCompletedUpload(ctx, "cycle", spendGiB(0.95), 1,
		config.StorageClassStandard, "us-east-1", "job", "w1", nil))

	require.NoError(t, monitor.MonitorBudgets(ctx))
	assert.Positive(t, atomic.LoadInt32(alerts),
		"the monitor must see the $0.95 the agent recorded against the $1 budget and alert")
}

// TestMonitorBudgets_SeesBudgetSetByAnotherProcess: a budget set after the
// monitor started is monitored on its next pass.
func TestMonitorBudgets_SeesBudgetSetByAnotherProcess(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	ctx := context.Background()
	srv, alerts := webhookCounter(t)

	admin, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, admin.UpdateAlertConfig(webhookAlerts(srv.URL)))
	require.NoError(t, admin.RecordCompletedUpload(ctx, "cycle", spendGiB(0.95), 1,
		config.StorageClassStandard, "us-east-1", "job", "w1", nil))

	monitor, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)

	require.NoError(t, admin.SetProjectBudget("w1", 1, 0, 0.8, 0.8))
	require.NoError(t, monitor.MonitorBudgets(ctx))
	assert.Positive(t, atomic.LoadInt32(alerts),
		"a budget set after the monitor loaded must be checked on its next pass")
}

// TestReload_S3Store: two agents on one s3:// store (the fleet case). After A
// records, B's reload counts A's spend against the shared global ceiling, and
// sees a budget set after it loaded.
func TestReload_S3Store(t *testing.T) {
	isolateBudgetStore(t)
	ctx := context.Background()
	f := newFakeS3()
	newMgr := func() *Manager {
		m, err := newManagerWithStore(testCostConfig(), aws.Config{}, nil, newTestS3Store(f))
		require.NoError(t, err)
		m.saveWait = noWait
		return m
	}
	require.NoError(t, newMgr().SetGlobalBudget(1, 0, 0.8, 0.8))
	a, b := newMgr(), newMgr()

	require.NoError(t, a.RecordCompletedUpload(ctx, "a", spendGiB(0.90), 1,
		config.StorageClassStandard, "us-east-1", "a", "a", nil))
	require.NoError(t, b.Reload())
	var be *BudgetExceededError
	require.ErrorAs(t, b.CheckProjectBudget("b", 0.90), &be, "A's recorded $0.90 counts against the $1 ceiling")

	require.NoError(t, newMgr().SetProjectBudget("b", 0.01, 0, 0.8, 0.8))
	require.NoError(t, b.Reload())
	require.ErrorAs(t, b.CheckProjectBudget("b", 0.05), &be)
	assert.Equal(t, "project", be.BudgetType, "the budget set after B loaded is enforced")
}

// saveFailStore is the local store with Save failing while fail is set.
type saveFailStore struct {
	localStore
	fail *atomic.Bool
}

func (s saveFailStore) Save(state LedgerState, tok Token) error {
	if s.fail.Load() {
		return errors.New("injected save failure")
	}
	return s.localStore.Save(state, tok)
}

// TestReload_KeepsUnsavedChanges: a record whose save failed still counts after
// a reload, alongside what another process saved, and the next save writes it
// once.
func TestReload_KeepsUnsavedChanges(t *testing.T) {
	isolateBudgetStore(t)
	var fail atomic.Bool
	m, err := newManagerWithStore(testCostConfig(), aws.Config{}, nil, saveFailStore{fail: &fail})
	require.NoError(t, err)
	m.saveWait = noWait

	fail.Store(true)
	m.GetReporter().RecordCost(CostRecord{JobID: "mine", ProjectID: "p", Cost: 1, SizeGB: 1, Currency: "USD"})
	require.Error(t, m.saveState())

	other, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	other.GetReporter().RecordCost(CostRecord{JobID: "theirs", ProjectID: "p", Cost: 2, SizeGB: 2, Currency: "USD"})
	require.NoError(t, other.saveState())

	require.NoError(t, m.Reload())
	assert.InDelta(t, 3.0, m.GetReporter().GetProjectCosts("p"), 1e-9, "the unsaved record and the other process's both count")

	fail.Store(false)
	require.NoError(t, m.saveState())
	stored, _, err := localStore{}.Load()
	require.NoError(t, err)
	assert.Len(t, stored.Records, 2, "the unsaved record is written once, beside the other process's")
}

// TestReload_ConfigFileBudgetKeepsPrecedence: a budget the config file sets
// wins over the store's for the same project after a reload, as it does at
// load, and is not written to the store.
func TestReload_ConfigFileBudgetKeepsPrecedence(t *testing.T) {
	isolateBudgetStore(t)
	cfg := testCostConfig()
	cfg.ProjectBudgets = map[string]config.ProjectBudget{"p": {ProjectID: "p", MaxBudget: 5}}
	m, err := NewManager(cfg, aws.Config{}, nil)
	require.NoError(t, err)

	other, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, other.SetProjectBudget("p", 100, 0, 0.8, 0.8))
	require.NoError(t, other.SetProjectBudget("q", 7, 0, 0.8, 0.8))

	require.NoError(t, m.Reload())
	assert.Equal(t, 5.0, m.config.ProjectBudgets["p"].MaxBudget, "the config file's budget wins")
	assert.Equal(t, 7.0, m.config.ProjectBudgets["q"].MaxBudget, "the store's other budgets load")

	m.GetReporter().RecordCost(CostRecord{JobID: "j", ProjectID: "p", Cost: 1, SizeGB: 1, Currency: "USD"})
	require.NoError(t, m.saveState())
	stored, _, err := localStore{}.Load()
	require.NoError(t, err)
	assert.Equal(t, 100.0, stored.ProjectBudgets["p"].MaxBudget, "the config file's budget is not copied into the store")
}

// TestReload_CarriedTotals: totals another process's save carried forward
// (#1275) count after a reload.
func TestReload_CarriedTotals(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)

	now := time.Now()
	require.NoError(t, localStore{}.Save(LedgerState{
		Version: StoreVersion,
		Records: []CostRecord{{JobID: "kept", ProjectID: "p", Cost: 1, SizeGB: 1, Currency: "USD", Timestamp: now}},
		Carried: map[string]CarriedTotals{"p": {Records: 4, Cost: 4, SizeGB: 4, First: now.AddDate(0, 0, -3), Last: now}},
	}, ""))

	require.NoError(t, m.Reload())
	assert.InDelta(t, 5.0, m.GetReporter().GetProjectCosts("p"), 1e-9)
	assert.InDelta(t, 5.0, m.GetReporter().GetProjectVolume("p"), 1e-9)
}

// TestReload_UnreadableStore: a store that can't be read is an error, and the
// view is left as it was.
func TestReload_UnreadableStore(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.SetProjectBudget("p", 10, 0, 0.8, 0.8))

	path, err := budgetStorePath()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))

	err = m.Reload()
	require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
	assert.Equal(t, 10.0, m.config.ProjectBudgets["p"].MaxBudget, "a failed reload keeps the view")
}

// TestReload_AlertConfigChange: an alert config another process saved is
// adopted, and the rebuilt notifier keeps the cooldowns, so a reload doesn't
// resend an alert the cooldown is holding back.
func TestReload_AlertConfigChange(t *testing.T) {
	isolateBudgetStore(t)
	srv, _ := webhookCounter(t)
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.UpdateAlertConfig(webhookAlerts(srv.URL)))
	held := cooldownKey{scope: "project:p", kind: AlertTypeCostThreshold, channel: "webhook"}
	m.notifier.cooldowns.entries[held] = cooldownEntry{at: time.Now(), until: time.Now().Add(time.Hour)}

	before := m.notifier
	require.NoError(t, m.Reload())
	assert.Same(t, before, m.notifier, "an unchanged alert config keeps the notifier")

	other, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	changed := webhookAlerts(srv.URL)
	changed.CooldownPeriod = 2 * time.Hour
	require.NoError(t, other.UpdateAlertConfig(changed))

	require.NoError(t, m.Reload())
	assert.NotSame(t, before, m.notifier, "a changed alert config rebuilds the notifier")
	assert.Equal(t, 2*time.Hour, m.GetAlertConfig().CooldownPeriod)
	assert.Contains(t, m.notifier.cooldowns.entries, held, "the cooldowns carry over")
}
