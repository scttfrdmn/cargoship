package cost

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testutil"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// cooldownFileForTest is where the alert cooldowns of a test's Manager are
// kept: beside its budget store file (isolateBudgetStore).
func cooldownFileForTest(t *testing.T) string {
	t.Helper()
	p, err := budgetStorePath()
	require.NoError(t, err)
	return filepath.Join(filepath.Dir(p), "alert_cooldowns.json")
}

// TestCooldown_EachGlobalBudgetHasItsOwn pins the #1679 review's point 8:
// every global alert had the cooldown scope "global", so the `--global` team
// ceiling and the legacy monthly budget (or a budget period) shared one, and
// the first to alert silenced the other for 24h.
func TestCooldown_EachGlobalBudgetHasItsOwn(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	mgr, err := NewManager(&config.CostControlConfig{MaxMonthlyBudget: 0.0001, AlertThreshold: 0.8}, aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, mgr.UpdateAlertConfig(&BudgetAlertConfig{
		Enabled: true, WebhookEnabled: true, WebhookURL: srv.URL, WebhookTimeout: 5 * time.Second,
		CooldownPeriod: 24 * time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
	}))
	require.NoError(t, mgr.SetGlobalBudget(0.0001, 0, 0.8, 0.75))

	require.NoError(t, mgr.RecordCompletedUpload(context.Background(), "f", gib, 1, config.StorageClassStandard, "us-east-1", "j1", "p", nil))
	assert.Equal(t, []BudgetAlertType{AlertTypeCostOverBudget, AlertTypeCostOverBudget}, log.types(),
		"the team ceiling's and the monthly budget's, each with a cooldown of its own")
}

// TestCooldown_HeldAcrossProcesses pins the review's point 9 (#1680): the
// cooldown lived in the memory of one process, so each new CLI process (an
// hourly cron `upload`, or `fleet monitor --once`) re-sent every alert it
// found. It is kept in a file beside the budget store's local file now.
func TestCooldown_HeldAcrossProcesses(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	ctx := context.Background()

	first := postRecordManager(t, srv.URL)
	require.NoError(t, first.SetProjectBudget("p", 0, 1, 0.8, 0.75))
	require.NoError(t, first.RecordCompletedUpload(ctx, "f", 2*gib, 1, config.StorageClassStandard, "us-east-1", "j1", "p", nil))
	require.Equal(t, []BudgetAlertType{AlertTypeVolumeOverQuota}, log.types())
	assert.FileExists(t, cooldownFileForTest(t))

	next := postRecordManager(t, srv.URL) // the next process
	require.NoError(t, next.RecordCompletedUpload(ctx, "f", gib, 1, config.StorageClassStandard, "us-east-1", "j2", "p", nil))
	assert.Len(t, log.types(), 1, "the next process is held by the first one's cooldown")
}

// TestCooldown_ACorruptFileIsAnEmptyCooldown: a cooldown file that can't be
// read holds nothing back, says so, and is written fresh on the next delivery.
func TestCooldown_ACorruptFileIsAnEmptyCooldown(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	path := cooldownFileForTest(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))
	srv, log := newAlertLog(t)
	var logs bytes.Buffer
	mgr, err := NewManager(&config.CostControlConfig{}, aws.Config{}, slog.New(slog.NewTextHandler(&logs, nil)))
	require.NoError(t, err)
	require.NoError(t, mgr.UpdateAlertConfig(&BudgetAlertConfig{
		Enabled: true, WebhookEnabled: true, WebhookURL: srv.URL, WebhookTimeout: 5 * time.Second,
		CooldownPeriod: 24 * time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
	}))
	require.NoError(t, mgr.SetProjectBudget("p", 0, 1, 0.8, 0.75))
	require.NoError(t, mgr.RecordCompletedUpload(context.Background(), "f", 2*gib, 1, config.StorageClassStandard, "us-east-1", "j1", "p", nil))

	assert.Len(t, log.types(), 1, "nothing is held back")
	assert.Contains(t, logs.String(), "alert cooldown", "the unreadable file is named")
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.True(t, json.Valid(b), "the file is written fresh")
}

// TestCooldown_FileKeepsOnlyLiveEntries: a save drops the entries past the
// cooldown period and keeps the live ones, another process's included.
func TestCooldown_FileKeepsOnlyLiveEntries(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	path := cooldownFileForTest(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	stamp := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339Nano) }
	seed := `{"version":1,"cooldowns":[` +
		`{"scope":"project:old","type":"cost_threshold","channel":"webhook","at":"` + stamp(-48*time.Hour) + `","until":"` + stamp(-24*time.Hour) + `"},` +
		`{"scope":"project:live","type":"cost_threshold","channel":"webhook","at":"` + stamp(-time.Hour) + `","until":"` + stamp(23*time.Hour) + `"}]}`
	require.NoError(t, os.WriteFile(path, []byte(seed), 0o600))

	srv, _ := newAlertLog(t)
	mgr := postRecordManager(t, srv.URL)
	require.NoError(t, mgr.SetProjectBudget("p", 0, 1, 0.8, 0.75))
	require.NoError(t, mgr.RecordCompletedUpload(context.Background(), "f", 2*gib, 1, config.StorageClassStandard, "us-east-1", "j1", "p", nil))

	b, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "project:old", "an expired entry is dropped")
	assert.Contains(t, string(b), "project:live", "a live one is kept")
	assert.Contains(t, string(b), "project:p", "this delivery is added")
}

// TestCooldown_SameTypeIsHeldWhateverItsSeverity pins the review's point 11:
// a more severe alert of the same scope, type and channel bypassed the
// cooldown, but each alert type has one severity, so the rule never fired for
// a real alert. It is gone: an alert of the same type is held.
func TestCooldown_SameTypeIsHeldWhateverItsSeverity(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	srv, log := newAlertLog(t)
	n := NewBudgetAlertNotifier(&BudgetAlertConfig{
		Enabled: true, WebhookEnabled: true, WebhookURL: srv.URL, WebhookTimeout: 5 * time.Second,
		CooldownPeriod: 24 * time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
	}, aws.Config{})
	ctx := context.Background()
	for _, sev := range []BudgetAlertSeverity{SeverityInfo, SeverityWarning, SeverityCritical} {
		require.NoError(t, n.SendAlert(ctx, &BudgetAlert{Type: AlertTypeBudgetProjection, Severity: sev, ProjectID: "p", Timestamp: time.Now()}))
	}
	assert.Len(t, log.types(), 1)
}

// TestCooldown_SharedByRebuiltNotifiers pins the review's point 12: a rebuilt
// notifier shares its predecessor's cooldowns (adoptAlertConfig), and they
// were a plain map, read and written by both with no lock.
func TestCooldown_SharedByRebuiltNotifiers(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	mgr := postRecordManager(t, srv.URL)
	old := mgr.notifier
	mgr.adoptAlertConfig(&BudgetAlertConfig{
		Enabled: true, WebhookEnabled: true, WebhookURL: srv.URL, WebhookTimeout: 6 * time.Second,
		CooldownPeriod: 24 * time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
	})
	rebuilt := mgr.notifier
	require.NotSame(t, old, rebuilt)

	ctx := context.Background()
	var wg sync.WaitGroup
	for i, n := range []*BudgetAlertNotifier{old, rebuilt, old, rebuilt} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, n.SendAlert(ctx, &BudgetAlert{Type: AlertTypeCostThreshold, Severity: SeverityWarning,
				ProjectID: string(rune('a' + i)), Timestamp: time.Now()}))
		}()
	}
	wg.Wait()
	assert.Len(t, log.types(), 4)
}

// TestRecordCompletedUpload_LogsEachAlert pins the review's point 10: with no
// channel configured (the default) the log was the only sign of a budget past
// its threshold, and the post-record check no longer wrote it.
func TestRecordCompletedUpload_LogsEachAlert(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	var logs bytes.Buffer
	mgr, err := NewManager(&config.CostControlConfig{}, aws.Config{}, slog.New(slog.NewTextHandler(&logs, nil)))
	require.NoError(t, err)
	require.NoError(t, mgr.SetProjectBudget("p", 0, 1, 0.8, 0.75))
	require.NoError(t, mgr.RecordCompletedUpload(context.Background(), "f", 2*gib, 1, config.StorageClassStandard, "us-east-1", "j1", "p", nil))
	assert.Contains(t, logs.String(), string(AlertTypeVolumeOverQuota), "the alert is logged though no channel sends it")
}

// TestRecordCompletedUpload_SeesABudgetSetSinceItStarted pins the review's
// point 13: a long-running process (ghostship run) built its Manager once,
// and the check after recording spend never saw a budget set after that.
func TestRecordCompletedUpload_SeesABudgetSetSinceItStarted(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	agent := postRecordManager(t, srv.URL) // started before the budget was set

	admin, err := NewManager(&config.CostControlConfig{}, aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, admin.SetProjectBudget("p", 0, 1, 0.8, 0.75))

	require.NoError(t, agent.RecordCompletedUpload(context.Background(), "f", 2*gib, 1, config.StorageClassStandard, "us-east-1", "j1", "p", nil))
	assert.Equal(t, []BudgetAlertType{AlertTypeVolumeOverQuota}, log.types(), "the budget set since is checked")
}
