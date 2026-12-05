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

// postRecordManager is a Manager with no legacy monthly budget, as every
// install has by default, whose notifier delivers to srvURL.
func postRecordManager(t *testing.T, srvURL string) *Manager {
	t.Helper()
	mgr, err := NewManager(&config.CostControlConfig{}, aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, mgr.UpdateAlertConfig(&BudgetAlertConfig{
		Enabled: true, WebhookEnabled: true, WebhookURL: srvURL, WebhookTimeout: 5 * time.Second,
		CooldownPeriod: 24 * time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
	}))
	return mgr
}

// TestRecordCompletedUpload_AlertsTheProjectsBudget pins #1679: the check
// after an upload returned at once unless the legacy MaxMonthlyBudget was set
// (it defaults to 0), and then looked at the global budget only. So no upload,
// sync, migrate, resume or ghostship cycle sent a project's alert, as the
// alerts guide says they do.
func TestRecordCompletedUpload_AlertsTheProjectsBudget(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	mgr := postRecordManager(t, srv.URL)
	ctx := context.Background()
	require.NoError(t, mgr.SetProjectBudget("p", 0, 1, 0.8, 0.75))

	require.NoError(t, mgr.RecordCompletedUpload(ctx, "u1", 2*gib, 1, config.StorageClassStandard, "us-east-1", "u1", "p", nil))
	assert.Equal(t, []BudgetAlertType{AlertTypeVolumeOverQuota}, log.types(), "the project's volume quota is passed")

	require.NoError(t, mgr.RecordCompletedUploadByClass(ctx, "u2", []ClassUsage{
		{StorageClass: config.StorageClassStandard, SizeBytes: gib, Objects: 1},
	}, "us-east-1", "u2", "p", nil))
	assert.Len(t, log.types(), 1, "a repeat is held by the notifier's cooldown")
}

// TestRecordCompletedUpload_AlertsTheGlobalCeiling: the `budget set --global`
// ceiling's alerts were never sent after an upload either.
func TestRecordCompletedUpload_AlertsTheGlobalCeiling(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	mgr := postRecordManager(t, srv.URL)
	ctx := context.Background()
	require.NoError(t, mgr.SetGlobalBudget(0, 1, 0.8, 0.75))

	require.NoError(t, mgr.RecordCompletedUpload(ctx, "u1", 2*gib, 1, config.StorageClassStandard, "us-east-1", "u1", "unbudgeted", nil))
	require.Equal(t, []BudgetAlertType{AlertTypeVolumeOverQuota}, log.types(), "the global volume ceiling is passed")
	log.mu.Lock()
	assert.True(t, log.alerts[0].IsGlobal)
	log.mu.Unlock()
}

// TestRecordOperationCost_AlertsTheProjectsBudget: the gated path
// (RecordOperationCost) checks the recorded project's budget too.
func TestRecordOperationCost_AlertsTheProjectsBudget(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	mgr := postRecordManager(t, srv.URL)
	ctx := context.Background()
	require.NoError(t, mgr.SetProjectBudget("p", 0, 10, 0.8, 0.75))

	require.NoError(t, mgr.RecordOperationCost(ctx, "upload", "f", 9*gib, 1, config.StorageClassStandard, "us-east-1", "j1", "p", nil))
	assert.Equal(t, []BudgetAlertType{AlertTypeVolumeThreshold}, log.types(), "past the project's 75% volume threshold")
}

// TestRecordCompletedUpload_NoBudgetNoAlert: with no budget set, recording
// spend sends nothing and fails nothing.
func TestRecordCompletedUpload_NoBudgetNoAlert(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	isolateBudgetStore(t)
	srv, log := newAlertLog(t)
	mgr := postRecordManager(t, srv.URL)
	require.NoError(t, mgr.RecordCompletedUpload(context.Background(), "u1", 2*gib, 1, config.StorageClassStandard, "us-east-1", "u1", "p", nil))
	assert.Empty(t, log.types())
}
