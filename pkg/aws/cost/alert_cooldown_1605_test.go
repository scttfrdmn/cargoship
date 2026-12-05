package cost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testutil"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// alertLog is a webhook server that records each alert it receives.
type alertLog struct {
	mu     sync.Mutex
	alerts []BudgetAlert
}

// types returns the type of each alert received, in order.
func (l *alertLog) types() []BudgetAlertType {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]BudgetAlertType, 0, len(l.alerts))
	for _, a := range l.alerts {
		out = append(out, a.Type)
	}
	return out
}

// newAlertLog starts a webhook server that records the alerts it receives,
// closed when the test ends.
func newAlertLog(t *testing.T) (*httptest.Server, *alertLog) {
	t.Helper()
	l := &alertLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a BudgetAlert
		if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		l.mu.Lock()
		l.alerts = append(l.alerts, a)
		l.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, l
}

// TestCooldown_StaleWriterDoesNotSilenceTheWritersBudget pins #1605 (a): a
// ghostship writer's budget project is its writer id, and fleet monitor sends
// the writer's stale-writer alert before it checks budgets. The cooldown was
// keyed on the project and channel alone, so "w1 is stale" silenced w1's
// over-budget alert for 24h.
func TestCooldown_StaleWriterDoesNotSilenceTheWritersBudget(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	mgr := staleWriterWebhookManager(t, srv.URL, 24*time.Hour)
	ctx := context.Background()

	require.NoError(t, mgr.SetProjectBudget("w1", 1, 0, 0.8, 0.75))
	mgr.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", ProjectID: "w1", Cost: 5})

	require.NoError(t, mgr.NotifyStaleWriter(ctx, "w1", 3*time.Hour, 2*time.Hour))
	require.NoError(t, mgr.MonitorBudgets(ctx))

	assert.Equal(t, []BudgetAlertType{AlertTypeStaleWriter, AlertTypeCostOverBudget}, log.types(),
		"a stale-writer alert must not hold back the writer's over-budget alert")
}

// TestCooldown_WarningDoesNotSilenceACritical pins #1605 (b): an 80%
// threshold warning held back the project's over-budget critical for the
// whole cooldown.
func TestCooldown_WarningDoesNotSilenceACritical(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	mgr := staleWriterWebhookManager(t, srv.URL, 24*time.Hour)
	ctx := context.Background()

	require.NoError(t, mgr.SetProjectBudget("p", 10, 0, 0.8, 0.75))
	mgr.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", ProjectID: "p", Cost: 8.5})
	require.NoError(t, mgr.MonitorBudgets(ctx))
	require.Equal(t, []BudgetAlertType{AlertTypeCostThreshold}, log.types())

	// The same warning again, within the cooldown: held back.
	require.NoError(t, mgr.MonitorBudgets(ctx))
	require.Equal(t, []BudgetAlertType{AlertTypeCostThreshold}, log.types(), "a repeat is held by the cooldown")

	mgr.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", ProjectID: "p", Cost: 50})
	require.NoError(t, mgr.MonitorBudgets(ctx))
	assert.Equal(t, []BudgetAlertType{AlertTypeCostThreshold, AlertTypeCostOverBudget}, log.types(),
		"the over-budget critical must be sent during the warning's cooldown")

	// And the critical is held by its own cooldown.
	require.NoError(t, mgr.MonitorBudgets(ctx))
	assert.Len(t, log.types(), 2, "a repeated critical is held by its own cooldown")
}

// TestCooldown_HigherSeverityBypasses pins #1605's severity rule on the
// notifier: an alert of the same scope, type and channel is held by the
// cooldown only when what was delivered was at least as severe.
func TestCooldown_HigherSeverityBypasses(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	srv, log := newAlertLog(t)
	n := NewBudgetAlertNotifier(&BudgetAlertConfig{
		Enabled: true, WebhookEnabled: true, WebhookURL: srv.URL, WebhookTimeout: 5 * time.Second,
		CooldownPeriod: 24 * time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
	}, aws.Config{})
	ctx := context.Background()
	send := func(sev BudgetAlertSeverity) {
		t.Helper()
		require.NoError(t, n.SendAlert(ctx, &BudgetAlert{Type: AlertTypeBudgetProjection, Severity: sev, ProjectID: "p", Timestamp: time.Now()}))
	}

	send(SeverityInfo)
	send(SeverityWarning) // more severe: sent
	send(SeverityInfo)    // less severe than what was delivered: held
	send(SeverityWarning) // as severe: held
	send(SeverityCritical)
	send(SeverityWarning)
	send(SeverityCritical)
	var sevs []BudgetAlertSeverity
	log.mu.Lock()
	for _, a := range log.alerts {
		sevs = append(sevs, a.Severity)
	}
	log.mu.Unlock()
	assert.Equal(t, []BudgetAlertSeverity{SeverityInfo, SeverityWarning, SeverityCritical}, sevs)
}

// TestCooldown_ScopesAreApart: the cooldown keeps a fleet writer, the budget
// project of the same id, and the global budget apart, and each alert type
// apart within them (#1605).
func TestCooldown_ScopesAreApart(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	srv, log := newAlertLog(t)
	n := NewBudgetAlertNotifier(&BudgetAlertConfig{
		Enabled: true, WebhookEnabled: true, WebhookURL: srv.URL, WebhookTimeout: 5 * time.Second,
		CooldownPeriod: 24 * time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
	}, aws.Config{})
	ctx := context.Background()
	alerts := []*BudgetAlert{
		{Type: AlertTypeStaleWriter, Severity: SeverityCritical, ProjectID: "w1"},
		{Type: AlertTypeCostOverBudget, Severity: SeverityCritical, ProjectID: "w1"},
		{Type: AlertTypeVolumeOverQuota, Severity: SeverityCritical, ProjectID: "w1"},
		{Type: AlertTypeCostOverBudget, Severity: SeverityCritical, IsGlobal: true},
		{Type: AlertTypeCostOverBudget, Severity: SeverityCritical, ProjectID: "global"},
		{Type: AlertTypeStaleWriter, Severity: SeverityCritical, ProjectID: "w2"},
	}
	for _, a := range alerts {
		require.NoError(t, n.SendAlert(ctx, a))
	}
	require.Len(t, log.types(), len(alerts), "every scope and type has its own cooldown")
	for _, a := range alerts {
		require.NoError(t, n.SendAlert(ctx, a))
	}
	assert.Len(t, log.types(), len(alerts), "and each is held by its own cooldown")
}

// legacyBudgetWebhookManager builds a Manager with a legacy monthly budget of
// $10 alerting at 80%, whose notifier delivers to srvURL.
func legacyBudgetWebhookManager(t *testing.T, srvURL string) *Manager {
	t.Helper()
	mgr, err := NewManager(&config.CostControlConfig{MaxMonthlyBudget: 10, AlertThreshold: 0.8}, aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, mgr.UpdateAlertConfig(&BudgetAlertConfig{
		Enabled: true, WebhookEnabled: true, WebhookURL: srvURL, WebhookTimeout: 5 * time.Second,
		CooldownPeriod: 24 * time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
	}))
	return mgr
}

// TestCheckAndSendBudgetAlerts_WarningDoesNotHoldBackTheCritical: the
// cost-recording path kept a cooldown of its own (budgetTracker.lastAlertSent),
// blind to alert type and severity. After the 80% warning it held back the
// over-budget critical for 24h, which the notifier's cooldown (#1605) sends.
func TestCheckAndSendBudgetAlerts_WarningDoesNotHoldBackTheCritical(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	mgr := legacyBudgetWebhookManager(t, srv.URL)
	ctx := context.Background()

	mgr.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", Cost: 8.5, Timestamp: time.Now()})
	require.NoError(t, mgr.checkAndSendBudgetAlerts(ctx, ""))
	require.Equal(t, []BudgetAlertType{AlertTypeCostThreshold}, log.types())

	mgr.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", Cost: 5, Timestamp: time.Now()})
	require.NoError(t, mgr.checkAndSendBudgetAlerts(ctx, ""))
	assert.Equal(t, []BudgetAlertType{AlertTypeCostThreshold, AlertTypeCostOverBudget}, log.types(),
		"the over-budget critical must be sent during the warning's cooldown")

	require.NoError(t, mgr.checkAndSendBudgetAlerts(ctx, ""))
	assert.Len(t, log.types(), 2, "a repeated critical is held by the notifier's cooldown")
}

// TestCheckAndSendBudgetAlerts_NothingDeliveredStartsNoCooldown: the outer
// cooldown started whenever the check returned no error, delivered or not.
// With alerts off, a check delivered nothing and started it, so once alerts
// were turned on (a Reload adopts `alerts configure` from another process) a
// long-running process held its alerts back for 24h.
func TestCheckAndSendBudgetAlerts_NothingDeliveredStartsNoCooldown(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	var got atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		got.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	mgr := legacyBudgetWebhookManager(t, srv.URL)
	on := BudgetAlertConfig{
		Enabled: true, WebhookEnabled: true, WebhookURL: srv.URL, WebhookTimeout: 5 * time.Second,
		CooldownPeriod: 24 * time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
	}
	off := on
	off.Enabled = false
	require.NoError(t, mgr.UpdateAlertConfig(&off))
	ctx := context.Background()
	mgr.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", Cost: 8.5, Timestamp: time.Now()})

	require.NoError(t, mgr.checkAndSendBudgetAlerts(ctx, ""))
	require.Zero(t, got.Load(), "alerts are off")
	require.NoError(t, mgr.UpdateAlertConfig(&on))
	require.NoError(t, mgr.checkAndSendBudgetAlerts(ctx, ""))
	assert.Equal(t, int32(1), got.Load(), "an alert that wasn't delivered is sent on the next check")
}

// TestCooldown_FleetConditionsAreApart: fleet monitor's alerts about a writer
// (stale, silent, unhealthy) and about an empty fleet all have the
// stale_writer type and critical severity, so they shared a cooldown: an
// unhealthy alert for w1 silenced w1's stale alert for 24h once its host died.
// Each condition has a cooldown of its own; the wire type stays stale_writer.
func TestCooldown_FleetConditionsAreApart(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	mgr := staleWriterWebhookManager(t, srv.URL, 24*time.Hour)
	ctx := context.Background()
	send := func() {
		t.Helper()
		require.NoError(t, mgr.NotifyUnhealthyWriter(ctx, "w1", "config_error", time.Hour, 2*time.Hour))
		require.NoError(t, mgr.NotifyStaleWriter(ctx, "w1", 3*time.Hour, 2*time.Hour))
		require.NoError(t, mgr.NotifySilentWriter(ctx, "w1", "no heartbeat", 3*time.Hour, 2*time.Hour))
		// The target is carried in ProjectID; one named like a writer shares its scope.
		require.NoError(t, mgr.NotifyEmptyFleet(ctx, "w1", "check the S3 URL", 2*time.Hour))
	}

	send()
	require.Len(t, log.types(), 4, "each condition has its own cooldown")
	for _, ty := range log.types() {
		assert.Equal(t, AlertTypeStaleWriter, ty, "the wire type is unchanged")
	}
	send()
	assert.Len(t, log.types(), 4, "and each is held by its own cooldown")
}

// TestCooldown_ExpiredEntriesArePruned: the cooldown map was never pruned, and
// a rebuilt notifier carries it over, so a long-running fleet monitor kept an
// entry for every writer, project and type it had ever alerted on.
func TestCooldown_ExpiredEntriesArePruned(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	srv, _ := newAlertLog(t)
	n := NewBudgetAlertNotifier(&BudgetAlertConfig{
		Enabled: true, WebhookEnabled: true, WebhookURL: srv.URL, WebhookTimeout: 5 * time.Second,
		CooldownPeriod: time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
	}, aws.Config{})
	expired := cooldownKey{scope: "fleet:gone", kind: AlertTypeStaleWriter, channel: "webhook"}
	held := cooldownKey{scope: "project:p", kind: AlertTypeCostThreshold, channel: "webhook"}
	n.cooldowns[expired] = cooldownEntry{at: time.Now().Add(-2 * time.Hour), severity: SeverityCritical}
	n.cooldowns[held] = cooldownEntry{at: time.Now(), severity: SeverityWarning}

	require.NoError(t, n.SendAlert(context.Background(), &BudgetAlert{Type: AlertTypeCostOverBudget, Severity: SeverityCritical, ProjectID: "q"}))
	assert.NotContains(t, n.cooldowns, expired, "an entry past the cooldown period is dropped")
	assert.Contains(t, n.cooldowns, held, "one still within it is kept")
}
