package cost

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testutil"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// volumePeriodManager is a Manager whose only budget is a monthly budget
// period with a 100 GB volume quota, no cost cap, and threshold.
func volumePeriodManager(t *testing.T, threshold float64) *Manager {
	t.Helper()
	isolateBudgetStore(t)
	m, err := NewManager(&config.CostControlConfig{BudgetPeriods: []config.BudgetPeriod{{
		Type: config.BudgetPeriodMonthly, MaxVolumeGB: 100, VolumeAlertThreshold: threshold,
	}}}, aws.Config{}, nil)
	require.NoError(t, err)
	return m
}

// alertTypes is the types of alerts, in order.
func alertTypes(alerts []*BudgetAlert) []BudgetAlertType {
	var out []BudgetAlertType
	for _, a := range alerts {
		out = append(out, a.Type)
	}
	return out
}

// TestBudgetPeriod_VolumeQuotaAlerts pins #1716: a budget period's
// volume_alert_threshold was validated and then read by nothing. The period's
// status had no volume fields, so its volume quota, which
// checkBudgetPeriodVolume enforces, never alerted, at its threshold or over
// it.
func TestBudgetPeriod_VolumeQuotaAlerts(t *testing.T) {
	m := volumePeriodManager(t, 0.5)
	m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", SizeGB: 60, Timestamp: time.Now()})

	status := m.GetGlobalBudgetStatus()
	assert.Equal(t, 100.0, status.MaxVolumeGB)
	assert.InDelta(t, 60, status.CurrentVolumeGB, 1e-9, "the volume the gate counts")
	assert.InDelta(t, 0.6, status.VolumeUsed, 1e-9)
	assert.Equal(t, 0.5, status.VolumeAlertThreshold)
	assert.True(t, status.VolumeAlertTriggered, "60% is past 50%")
	assert.False(t, status.OverVolume)

	alerts, err := m.CheckBudgetAlerts(context.Background(), "")
	require.NoError(t, err)
	require.Equal(t, []BudgetAlertType{AlertTypeVolumeThreshold}, alertTypes(alerts))
	assert.True(t, alerts[0].IsGlobal)
	assert.InDelta(t, 50, alerts[0].VolumeThresholdPercent, 1e-9)

	m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", SizeGB: 50, Timestamp: time.Now()})
	alerts, err = m.CheckBudgetAlerts(context.Background(), "")
	require.NoError(t, err)
	assert.Equal(t, []BudgetAlertType{AlertTypeVolumeOverQuota}, alertTypes(alerts), "110 GB of 100")
}

// TestBudgetPeriod_ZeroVolumeThresholdSendsNoThresholdAlert: 0 is no threshold
// alert, as everywhere else (#1609). Going over the quota still alerts. (A
// projection past the quota can alert too, depending on the day of the
// month, so this looks for the threshold alert only.)
func TestBudgetPeriod_ZeroVolumeThresholdSendsNoThresholdAlert(t *testing.T) {
	m := volumePeriodManager(t, 0)
	m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", SizeGB: 90, Timestamp: time.Now()})
	alerts, err := m.CheckBudgetAlerts(context.Background(), "")
	require.NoError(t, err)
	assert.NotContains(t, alertTypes(alerts), AlertTypeVolumeThreshold, "90% with no threshold")
	assert.False(t, m.GetGlobalBudgetStatus().VolumeAlertTriggered)

	m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", SizeGB: 20, Timestamp: time.Now()})
	alerts, err = m.CheckBudgetAlerts(context.Background(), "")
	require.NoError(t, err)
	assert.Equal(t, []BudgetAlertType{AlertTypeVolumeOverQuota}, alertTypes(alerts), "over the quota")
}

// TestBudgetPeriod_VolumeQuotaOutsideThePeriodDoesNotCount: the status counts
// the volume recorded inside the period's bounds, as the gate does.
func TestBudgetPeriod_VolumeQuotaOutsideThePeriodDoesNotCount(t *testing.T) {
	m := volumePeriodManager(t, 0.5)
	m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", SizeGB: 90, Timestamp: time.Now().AddDate(0, -2, 0)})
	m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", SizeGB: 10, Timestamp: time.Now()})
	status := m.GetGlobalBudgetStatus()
	assert.InDelta(t, 10, status.CurrentVolumeGB, 1e-9)
	assert.False(t, status.VolumeAlertTriggered)
	require.NoError(t, m.CheckProjectVolumeQuota("", 85), "the gate agrees: 95 GB fits")
	require.Error(t, m.CheckProjectVolumeQuota("", 95))
}

// TestBudgetPeriod_VolumeAlertAfterRecordingOncePerCooldown: the check after
// an upload sends the period's volume alert, once per cooldown.
func TestBudgetPeriod_VolumeAlertAfterRecordingOncePerCooldown(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	m := volumePeriodManager(t, 0.5)
	srv, log := newAlertLog(t)
	require.NoError(t, m.UpdateAlertConfig(&BudgetAlertConfig{
		Enabled: true, WebhookEnabled: true, WebhookURL: srv.URL, WebhookTimeout: 5 * time.Second,
		CooldownPeriod: 24 * time.Hour, SendProjectAlerts: true, SendGlobalAlerts: true,
	}))
	ctx := context.Background()
	m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", SizeGB: 59, Timestamp: time.Now()})

	require.NoError(t, m.RecordCompletedUpload(ctx, "u1", gib, 1, config.StorageClassStandard, "us-east-1", "u1", "", nil))
	assert.Equal(t, []BudgetAlertType{AlertTypeVolumeThreshold}, log.types(), "60 GB of 100, past 50%")
	require.NoError(t, m.RecordCompletedUpload(ctx, "u2", gib, 1, config.StorageClassStandard, "us-east-1", "u2", "", nil))
	assert.Len(t, log.types(), 1, "a repeat is held by the cooldown")
}

// TestBudgetPeriod_VolumeProjection: the period projects its volume to its
// end as it projects its spend, and a projection past the quota alerts.
func TestBudgetPeriod_VolumeProjection(t *testing.T) {
	isolateBudgetStore(t)
	now := time.Now()
	start, end := now.AddDate(0, 0, -9), now.AddDate(0, 0, 21)
	m, err := NewManager(&config.CostControlConfig{BudgetPeriods: []config.BudgetPeriod{{
		Type: config.BudgetPeriodCustom, StartDate: &start, EndDate: &end, MaxVolumeGB: 100, VolumeAlertThreshold: 0.75,
	}}}, aws.Config{}, nil)
	require.NoError(t, err)
	m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", SizeGB: 40, Timestamp: now})

	status := m.GetGlobalBudgetStatus()
	assert.Greater(t, status.ProjectedEOPVolume, 120.0, "about 4 GB a day for 21 more days")
	assert.True(t, status.WillExceedVolume)
	alerts, err := m.CheckBudgetAlerts(context.Background(), "")
	require.NoError(t, err)
	assert.Equal(t, []BudgetAlertType{AlertTypeVolumeProjection}, alertTypes(alerts), "40% is under the threshold")
}

// TestNewManager_WarnsOfAPeriodVolumeQuotaWithoutAThreshold: a period with a
// volume quota and no volume_alert_threshold alerts only once it is over the
// quota, and NewManager says so, as it does for a cost limit (#1609).
func TestNewManager_WarnsOfAPeriodVolumeQuotaWithoutAThreshold(t *testing.T) {
	isolateBudgetStore(t)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	_, err := NewManager(&config.CostControlConfig{BudgetPeriods: []config.BudgetPeriod{{
		Type: config.BudgetPeriodMonthly, MaxVolumeGB: 100,
	}}}, aws.Config{}, logger)
	require.NoError(t, err)
	assert.Contains(t, logs.String(), "volume_alert_threshold")

	logs.Reset()
	_, err = NewManager(&config.CostControlConfig{BudgetPeriods: []config.BudgetPeriod{{
		Type: config.BudgetPeriodMonthly, MaxVolumeGB: 100, VolumeAlertThreshold: 0.75,
	}}}, aws.Config{}, logger)
	require.NoError(t, err)
	assert.NotContains(t, logs.String(), "volume_alert_threshold")
}
