package cost

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

// seedCooldownFile writes a cooldown file holding one entry for project p's
// volume_over_quota alert on the webhook, delivered at at and holding until
// until.
func seedCooldownFile(t *testing.T, path, scope string, at, until time.Time) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	doc := fmt.Sprintf(`{"version":1,"cooldowns":[{"scope":%q,"type":"volume_over_quota","channel":"webhook","at":%q,"until":%q}]}`,
		scope, at.UTC().Format(time.RFC3339Nano), until.UTC().Format(time.RFC3339Nano))
	require.NoError(t, os.WriteFile(path, []byte(doc), 0o600))
}

// TestCooldown_ARunningProcessSeesAnotherProcesssDelivery pins round 4 of the
// #1679 review, point 1: the file was read on first use only, so a
// long-running `ghostship run` or `fleet monitor` never saw an alert a cron
// `upload` on the same host sent after that, and sent it again.
func TestCooldown_ARunningProcessSeesAnotherProcesssDelivery(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	ctx := context.Background()

	daemon := postRecordManager(t, srv.URL)
	require.NoError(t, daemon.SetProjectBudget("p", 0, 1, 0.8, 0.75))
	require.NoError(t, daemon.SetProjectBudget("q", 0, 1, 0.8, 0.75))
	// It has read the cooldown file: it delivered q's alert.
	require.NoError(t, daemon.RecordCompletedUpload(ctx, "f", 2*gib, 1, config.StorageClassStandard, "us-east-1", "j1", "q", nil))
	require.Len(t, log.types(), 1)

	cron := postRecordManager(t, srv.URL) // a cron upload on the same host
	require.NoError(t, cron.RecordCompletedUpload(ctx, "f", 2*gib, 1, config.StorageClassStandard, "us-east-1", "j2", "p", nil))
	require.Len(t, log.types(), 2)

	require.NoError(t, daemon.RecordCompletedUpload(ctx, "f", gib, 1, config.StorageClassStandard, "us-east-1", "j3", "p", nil))
	assert.Len(t, log.types(), 2, "the running process is held by the cron run's delivery")
}

// TestCooldown_DeletingTheFileClearsThem: a running process follows the file,
// so deleting it clears the cooldowns, as the upgrading note says.
func TestCooldown_DeletingTheFileClearsThem(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	ctx := context.Background()
	mgr := postRecordManager(t, srv.URL)
	require.NoError(t, mgr.SetProjectBudget("p", 0, 1, 0.8, 0.75))
	require.NoError(t, mgr.RecordCompletedUpload(ctx, "f", 2*gib, 1, config.StorageClassStandard, "us-east-1", "j1", "p", nil))
	require.Len(t, log.types(), 1)

	require.NoError(t, os.Remove(cooldownFileForTest(t)))
	require.NoError(t, mgr.RecordCompletedUpload(ctx, "f", gib, 1, config.StorageClassStandard, "us-east-1", "j2", "p", nil))
	assert.Len(t, log.types(), 2)
}

// TestCooldown_KeptForTheStoreItWasBuiltOn pins point 2: the path came from
// budgetStorePath, which knows only CARGOSHIP_BUDGET_STORE and the default, so
// a store named by --store or cost_control.budget_store_location had the
// default store's cooldowns.
func TestCooldown_KeptForTheStoreItWasBuiltOn(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	ctx := context.Background()
	store := filepath.Join(t.TempDir(), "team", "budgets.json")
	mgr, err := NewManagerWithStoreSpec(ctx, &config.CostControlConfig{}, aws.Config{}, nil, store)
	require.NoError(t, err)
	require.NoError(t, mgr.UpdateAlertConfig(&BudgetAlertConfig{
		Enabled: true, WebhookEnabled: true, WebhookURL: srv.URL, WebhookTimeout: 5 * time.Second,
		CooldownPeriod: 24 * time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
	}))
	require.NoError(t, mgr.SetProjectBudget("p", 0, 1, 0.8, 0.75))
	require.NoError(t, mgr.RecordCompletedUpload(ctx, "f", 2*gib, 1, config.StorageClassStandard, "us-east-1", "j1", "p", nil))
	require.Len(t, log.types(), 1)

	own, err := alertCooldownsPath(localStore{path: store})
	require.NoError(t, err)
	assert.FileExists(t, own)
	assert.NoFileExists(t, cooldownFileForTest(t), "not the default store's")
}

// TestCooldown_AnS3StoresAreKeptInTheDataDirectory: with an s3:// store the
// cooldowns stay per host, in cargoship's data directory, named for the store.
func TestCooldown_AnS3StoresAreKeptInTheDataDirectory(t *testing.T) {
	isolateBudgetStore(t)
	path, err := alertCooldownsPath(newTestS3Store(newFakeS3()))
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(os.Getenv("XDG_DATA_HOME"), "cargoship"), filepath.Dir(path))
	local, err := alertCooldownsPath(localStore{})
	require.NoError(t, err)
	assert.NotEqual(t, local, path, "apart from the local store's")
}

// TestCooldown_AShortPeriodKeepsALongOnesEntries pins point 4: a save pruned
// by the saving process's cooldown period, so a process with a 1h period
// deleted a 24h daemon's entries, and the daemon re-sent those alerts.
func TestCooldown_AShortPeriodKeepsALongOnesEntries(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	path := cooldownFileForTest(t)
	now := time.Now()
	seedCooldownFile(t, path, "project:daemons", now.Add(-2*time.Hour), now.Add(22*time.Hour))

	srv, log := newAlertLog(t)
	mgr, err := NewManager(&config.CostControlConfig{}, aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, mgr.UpdateAlertConfig(&BudgetAlertConfig{
		Enabled: true, WebhookEnabled: true, WebhookURL: srv.URL, WebhookTimeout: 5 * time.Second,
		CooldownPeriod: time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
	}))
	require.NoError(t, mgr.SetProjectBudget("p", 0, 1, 0.8, 0.75))
	require.NoError(t, mgr.RecordCompletedUpload(context.Background(), "f", 2*gib, 1, config.StorageClassStandard, "us-east-1", "j1", "p", nil))
	require.Len(t, log.types(), 1)

	b, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(b), "project:daemons", "an entry within its own cooldown is kept")
}

// TestCooldown_AnEntryFromTheFutureHoldsNothing pins point 5: an entry dated
// ahead of the clock (it ran ahead, then was set back) held its alert back for
// as long as the clock had been ahead.
func TestCooldown_AnEntryFromTheFutureHoldsNothing(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	now := time.Now()
	seedCooldownFile(t, cooldownFileForTest(t), "project:p", now.Add(48*time.Hour), now.Add(72*time.Hour))

	srv, log := newAlertLog(t)
	mgr := postRecordManager(t, srv.URL)
	require.NoError(t, mgr.SetProjectBudget("p", 0, 1, 0.8, 0.75))
	require.NoError(t, mgr.RecordCompletedUpload(context.Background(), "f", 2*gib, 1, config.StorageClassStandard, "us-east-1", "j1", "p", nil))
	assert.Equal(t, []BudgetAlertType{AlertTypeVolumeOverQuota}, log.types())
}

// TestCooldown_ConcurrentChecksDeliverOnce pins point 6: the cooldown was
// checked before a send and set after it, so checks running at once all
// passed the check and all delivered. A send now reserves its key first.
func TestCooldown_ConcurrentChecksDeliverOnce(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	var hits atomic.Int32
	arrived := make(chan struct{}, 16)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		arrived <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	n := NewBudgetAlertNotifier(&BudgetAlertConfig{
		Enabled: true, WebhookEnabled: true, WebhookURL: srv.URL, WebhookTimeout: 30 * time.Second,
		CooldownPeriod: 24 * time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
	}, aws.Config{})
	ctx := context.Background()
	send := func() {
		assert.NoError(t, n.SendAlert(ctx, &BudgetAlert{Type: AlertTypeCostOverBudget, Severity: SeverityCritical, ProjectID: "p", Timestamp: time.Now()}))
	}

	var first, others sync.WaitGroup
	first.Go(send)
	<-arrived // the first check is delivering
	for range 3 {
		others.Go(send)
	}
	othersDone := make(chan struct{})
	go func() { others.Wait(); close(othersDone) }()
	select {
	case <-othersDone: // held back while the first was delivering
	case <-arrived: // a second delivery
	}
	close(release)
	first.Wait()
	<-othersDone
	assert.Equal(t, int32(1), hits.Load(), "one delivery")
}

// TestRecordCompletedUpload_LogsARepeatAtDebug pins point 7: each record
// logged each alert as a warning, held by the cooldown or not, so a 5-minute
// ghostship cycle wrote 288 warnings a day for one budget. The log has a
// cooldown of its own now; a repeat within it is logged at debug level.
func TestRecordCompletedUpload_LogsARepeatAtDebug(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mgr, err := NewManager(&config.CostControlConfig{}, aws.Config{}, logger)
	require.NoError(t, err)
	require.NoError(t, mgr.SetProjectBudget("p", 0, 1, 0.8, 0.75))
	for i := range 3 {
		require.NoError(t, mgr.RecordCompletedUpload(context.Background(), "f", 2*gib, 1, config.StorageClassStandard, "us-east-1", fmt.Sprintf("j%d", i), "p", nil))
	}
	assert.Equal(t, 1, strings.Count(logs.String(), `level=WARN msg="budget alert"`), "warned once")
	assert.Equal(t, 2, strings.Count(logs.String(), `level=DEBUG msg="budget alert"`), "the repeats at debug level")
}
