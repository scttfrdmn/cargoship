package cost

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testutil"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestNotifyBudgetCheckFailed pins #2352's alert: fleet monitor's budget
// check that fails goes out as a stale-writer alert for the fleet, naming
// why, as a failed listing does (#2304), so the channels and the
// WriterStaleSeconds alarm that catch a stale writer catch it too. It has a
// cooldown of its own: a second failure within it isn't sent again, and it
// doesn't hold back the fleet's failed-listing alert.
func TestNotifyBudgetCheckFailed(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	srv, log := newAlertLog(t)
	mgr := staleWriterWebhookManager(t, srv.URL, time.Hour)
	ctx := context.Background()

	checkErr := errors.New("monitor budgets: reload budgets: parse budgets.json: unexpected end of JSON input")
	require.NoError(t, mgr.NotifyBudgetCheckFailed(ctx, "s3://b/nas", checkErr, 2*time.Hour))
	require.NoError(t, mgr.NotifyBudgetCheckFailed(ctx, "s3://b/nas", checkErr, 2*time.Hour)) // within the cooldown
	require.NoError(t, mgr.NotifyFleetListFailed(ctx, "s3://b/nas", errors.New("throttled"), 2*time.Hour))

	log.mu.Lock()
	got := append([]BudgetAlert(nil), log.alerts...)
	log.mu.Unlock()
	require.Len(t, got, 2, "one budget-check alert in the cooldown, and the failed listing's own")
	a := got[0]
	assert.Equal(t, AlertTypeStaleWriter, a.Type)
	assert.Equal(t, SeverityCritical, a.Severity)
	assert.Equal(t, "s3://b/nas", a.ProjectID)
	assert.Contains(t, a.Description, "fleet monitor could not check the budgets, so no budget alert is sent")
	assert.Contains(t, a.Description, "unexpected end of JSON input")
	assert.Contains(t, a.Recommendation, "budget store")
	assert.Equal(t, (2 * time.Hour).Seconds(), a.StaleSeconds)
	assert.True(t, a.ActionRequired)
	assert.Contains(t, got[1].Description, "could not list the writers")
}

// TestMonitorBudgets_ReportsABudgetItCouldntCheckOrAlertOn pins the rest of
// #2352: MonitorBudgets checked each budget and only logged one it couldn't
// check, or whose alert failed to send, and returned nil, so fleet monitor
// --once exited 0 with a budget alert lost, and the monitor alerted on
// nothing. It still checks every budget, and returns each failure.
func TestMonitorBudgets_ReportsABudgetItCouldntCheckOrAlertOn(t *testing.T) {
	isolateBudgetStore(t)
	testutil.RequireNoGoroutineLeak(t)

	var count int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&count, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	mgr, err := NewManager(&config.CostControlConfig{
		ProjectBudgets: map[string]config.ProjectBudget{
			"project1": {ProjectID: "project1", MaxBudget: 100.0, AlertThreshold: 0.8},
		},
	}, aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, mgr.UpdateAlertConfig(&BudgetAlertConfig{
		Enabled:           true,
		WebhookEnabled:    true,
		WebhookURL:        server.URL,
		WebhookTimeout:    5 * time.Second,
		CooldownPeriod:    time.Hour,
		SendProjectAlerts: true,
	}))
	ctx := context.Background()
	oneTB := int64(1000 * 1024 * 1024 * 1024)
	for range 5 {
		_ = mgr.GetReporter().RecordArchivalCost(ctx, "f.dat", oneTB, 0, config.StorageClassStandard, "us-east-1", "job1", "project1", nil)
	}

	err = mgr.MonitorBudgets(ctx)
	require.Error(t, err, "a budget alert that failed to send is a failed check")
	assert.Contains(t, err.Error(), "project1")
	assert.Contains(t, err.Error(), "webhook alert failed")
	assert.Positive(t, atomic.LoadInt32(&count), "the alert was tried")
}

// TestSlackPayload_ProjectIsOneLine pins #2352's hardening: the Slack
// payload's Project field is made printable, as #2305 makes the email's
// Subject. A fleet alert's ProjectID is a writer id from an S3 key, which
// nothing checks.
func TestSlackPayload_ProjectIsOneLine(t *testing.T) {
	n := NewBudgetAlertNotifier(&BudgetAlertConfig{Enabled: true}, aws.Config{})
	payload := n.buildSlackPayload(&BudgetAlert{Type: AlertTypeStaleWriter, Severity: SeverityCritical,
		ProjectID: "w1\r\nInjected: yes\x1b[31m\u202e", Timestamp: time.Now()})
	attachments, ok := payload["attachments"].([]map[string]interface{})
	require.True(t, ok)
	fields, ok := attachments[0]["fields"].([]map[string]interface{})
	require.True(t, ok)
	var project string
	for _, f := range fields {
		if f["title"] == "Project" {
			project, _ = f["value"].(string)
		}
	}
	assert.Equal(t, "w1  Injected: yes[31m", project)
	assert.False(t, strings.ContainsAny(project, "\r\n\x1b\u202e"), "%q", project)
}
