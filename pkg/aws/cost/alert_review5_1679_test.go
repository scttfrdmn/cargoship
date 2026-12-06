package cost

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testutil"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestLogAlert_EachProcessWarnsOnce pins round 5 of the #1679 review, item 7:
// the log's cooldown was kept in the cooldown file, so an interactive `upload`
// was silenced by a cron run or a daemon on the same host, and its stderr
// warning was the only signal it had. The log's cooldown is in each process's
// memory: each process warns once, a long-running one once per cooldown.
func TestLogAlert_EachProcessWarnsOnce(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	ctx := context.Background()
	process := func(job string) string {
		t.Helper()
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		mgr, err := NewManager(&config.CostControlConfig{}, aws.Config{}, logger)
		require.NoError(t, err)
		require.NoError(t, mgr.SetProjectBudget("p", 0, 1, 0.8, 0.75))
		for i := range 2 {
			require.NoError(t, mgr.RecordCompletedUpload(ctx, "f", 2*gib, 1, config.StorageClassStandard, "us-east-1", fmt.Sprintf("%s-%d", job, i), "p", nil))
		}
		return logs.String()
	}
	for _, job := range []string{"cron", "interactive"} {
		logs := process(job)
		assert.Equal(t, 1, strings.Count(logs, `level=WARN msg="budget alert"`), "%s warns once", job)
		assert.Equal(t, 1, strings.Count(logs, `level=DEBUG msg="budget alert"`), "%s logs its repeat at debug level", job)
	}
}

// TestCooldown_KeptInTheDataDirectoryPerStore pins item a: the file was kept
// beside a local store's file, so a store on NFS or EFS shared it between
// hosts with an unlocked read, modify and rename. It is in this host's data
// directory now, named for the store, so each store's cooldowns stay apart.
func TestCooldown_KeptInTheDataDirectoryPerStore(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	ctx := context.Background()
	dataDir := filepath.Join(os.Getenv("XDG_DATA_HOME"), "cargoship")
	shared := filepath.Join(t.TempDir(), "nfs", "budgets.json")

	for _, spec := range []string{"", shared} { // the default store, and one --store names
		mgr, err := NewManagerWithStoreSpec(ctx, &config.CostControlConfig{}, aws.Config{}, nil, spec)
		require.NoError(t, err)
		require.NoError(t, mgr.UpdateAlertConfig(&BudgetAlertConfig{
			Enabled: true, WebhookEnabled: true, WebhookURL: srv.URL, WebhookTimeout: 5 * time.Second,
			CooldownPeriod: 24 * time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
		}))
		require.NoError(t, mgr.SetProjectBudget("p", 0, 1, 0.8, 0.75))
		require.NoError(t, mgr.RecordCompletedUpload(ctx, "f", 2*gib, 1, config.StorageClassStandard, "us-east-1", "j", "p", nil))
	}
	assert.Len(t, log.types(), 2, "each store's project p alerts: their cooldowns are apart")
	assert.NoFileExists(t, filepath.Join(filepath.Dir(shared), "alert_cooldowns.json"), "not beside the shared store")
	files, err := filepath.Glob(filepath.Join(dataDir, "alert_cooldowns-*.json"))
	require.NoError(t, err)
	assert.Len(t, files, 2, "one per store, in this host's data directory")
}

// TestCooldown_SeesARewriteWithinOneMtimeTick pins item b: a rewrite was seen
// only when the file's mtime or size changed, or os.SameFile said it was
// another file, which on Windows it says only by path, so it is the same file
// after a rename. A rewrite of the same size within one mtime tick was never
// read. The file is re-read while its mtime is too recent to tell.
func TestCooldown_SeesARewriteWithinOneMtimeTick(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alert_cooldowns.json")
	now := time.Now().UTC().Truncate(time.Second)
	k := cooldownKey{scope: "project:p", kind: AlertTypeVolumeOverQuota, channel: "webhook"}
	seedCooldownFile(t, path, k.scope, now.Add(-2*time.Hour), now.Add(-time.Hour)) // expired
	c := newAlertCooldowns()
	c.keepIn(path, nil)
	require.Empty(t, c.reserve(k, 24*time.Hour))
	c.release(k)
	fi, err := os.Stat(path)
	require.NoError(t, err)

	// Another process rewrites it in place, the same size, in the same tick.
	seedCooldownFile(t, path, k.scope, now.Add(-30*time.Minute), now.Add(23*time.Hour))
	require.NoError(t, os.Chtimes(path, fi.ModTime(), fi.ModTime()))
	fi2, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, fi.Size(), fi2.Size())
	require.True(t, os.SameFile(fi, fi2))

	assert.Equal(t, cooldownHeld, c.reserve(k, 24*time.Hour), "the rewrite is read")
}

// TestCooldown_ARereadKeepsThisProcesssEntries pins item c: a re-read
// replaced this process's entries with the file's, so a process whose own
// save failed lost its deliveries at the next re-read and sent them again.
func TestCooldown_ARereadKeepsThisProcesssEntries(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, "alert_cooldowns.json")
	k := cooldownKey{scope: "project:p", kind: AlertTypeVolumeOverQuota, channel: "webhook"}
	other := cooldownKey{scope: "project:q", kind: AlertTypeVolumeOverQuota, channel: "webhook"}
	var logs bytes.Buffer
	c := newAlertCooldowns()
	c.keepIn(path, slog.New(slog.NewTextHandler(&logs, nil)))

	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	require.Empty(t, c.reserve(k, 24*time.Hour))
	c.delivered(k, 24*time.Hour) // its save fails
	if _, err := os.Stat(path); err == nil {
		t.Skip("the directory can't be made unwritable here (root, or Windows)")
	}
	require.Contains(t, logs.String(), "can't save the alert cooldowns")
	require.NoError(t, os.Chmod(dir, 0o700))

	b := newAlertCooldowns() // another process delivers another alert
	b.keepIn(path, nil)
	require.Empty(t, b.reserve(other, 24*time.Hour))
	b.delivered(other, 24*time.Hour)

	assert.Equal(t, cooldownHeld, c.reserve(k, 24*time.Hour), "this process's delivery still holds")
	assert.Equal(t, cooldownHeld, c.reserve(other, 24*time.Hour), "and the other's is read")
}

// TestCooldown_APeriodsAlertDoesNotHoldTheNextPeriods pins item d: a global
// budget period's scope had no period in it, so an alert sent on Jan 31 held
// back Feb 1's alert for the new period. The scope has the period's start.
func TestCooldown_APeriodsAlertDoesNotHoldTheNextPeriods(t *testing.T) {
	now := time.Now()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	lastMonth := monthStart.AddDate(0, -1, 0)
	tests := []struct {
		name   string
		cfg    *config.CostControlConfig
		scopes []string // the previous period's, as each form named it
	}{
		{
			name: "budget period",
			cfg: &config.CostControlConfig{BudgetPeriods: []config.BudgetPeriod{
				{Type: config.BudgetPeriodMonthly, MaxBudget: 0.0001, AlertThreshold: 0.8},
			}},
			scopes: []string{"global:period:monthly", "global:period:monthly:" + lastMonth.Format("2006-01-02")},
		},
		{
			name:   "legacy monthly budget",
			cfg:    &config.CostControlConfig{MaxMonthlyBudget: 0.0001, AlertThreshold: 0.8},
			scopes: []string{"global:monthly", "global:monthly:" + lastMonth.Format("2006-01")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testutil.RequireNoGoroutineLeak(t)
			isolateBudgetStore(t)
			path := cooldownFileForTest(t)
			var recs []string
			for _, s := range tt.scopes { // an hour ago: within the cooldown, in the last period
				recs = append(recs, fmt.Sprintf(`{"scope":%q,"type":"cost_over_budget","channel":"webhook","at":%q,"until":%q}`,
					s, now.Add(-time.Hour).UTC().Format(time.RFC3339Nano), now.Add(23*time.Hour).UTC().Format(time.RFC3339Nano)))
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(`{"version":1,"cooldowns":[`+strings.Join(recs, ",")+`]}`), 0o600))

			srv, log := newAlertLog(t)
			mgr, err := NewManager(tt.cfg, aws.Config{}, nil)
			require.NoError(t, err)
			require.NoError(t, mgr.UpdateAlertConfig(&BudgetAlertConfig{
				Enabled: true, WebhookEnabled: true, WebhookURL: srv.URL, WebhookTimeout: 5 * time.Second,
				CooldownPeriod: 24 * time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
			}))
			require.NoError(t, mgr.RecordCompletedUpload(context.Background(), "f", gib, 1, config.StorageClassStandard, "us-east-1", "j", "p", nil))
			assert.Equal(t, []BudgetAlertType{AlertTypeCostOverBudget}, log.types(), "this period's alert is sent")
		})
	}
}

// TestSaveState_KeepsAnAlertSecretSetInThisProcess pins item e: a save
// adopted the store's alert config, and a config another process had changed
// rebuilt the notifier with the secrets of the environment only, so a webhook
// URL this process was given (alerts configure --webhook-url) was dropped. A
// save adopts the budgets and spend; Reload adopts the alert config.
func TestSaveState_KeepsAnAlertSecretSetInThisProcess(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	mgr, err := NewManager(&config.CostControlConfig{}, aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, mgr.UpdateAlertConfig(&BudgetAlertConfig{
		Enabled: true, WebhookEnabled: true, WebhookURL: srv.URL, WebhookTimeout: 5 * time.Second,
		CooldownPeriod: 24 * time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
	}))

	other, err := NewManager(&config.CostControlConfig{}, aws.Config{}, nil) // another process
	require.NoError(t, err)
	require.NoError(t, other.UpdateAlertConfig(&BudgetAlertConfig{
		Enabled: true, WebhookEnabled: true, WebhookTimeout: 5 * time.Second,
		CooldownPeriod: 12 * time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
	}))

	require.NoError(t, mgr.SetProjectBudget("p", 0, 1, 0.8, 0.75)) // a save
	require.NoError(t, mgr.notifier.SendAlert(context.Background(), &BudgetAlert{
		Type: AlertTypeVolumeOverQuota, Severity: SeverityCritical, ProjectID: "p", Timestamp: time.Now(),
	}))
	assert.Equal(t, []BudgetAlertType{AlertTypeVolumeOverQuota}, log.types(), "delivered to this process's webhook URL")
}
