package cmd

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runAlerts runs `cargoship alerts ARGS...` and returns everything it printed,
// on stdout and through cobra.
func runAlerts(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	var err error
	out := captureStdout(t, func() {
		root := NewRootCmd(&buf)
		root.SetArgs(append([]string{"alerts"}, args...))
		root.SetOut(&buf)
		root.SetErr(&buf)
		err = root.Execute()
	})
	return out + buf.String(), err
}

// alertsStore points the budget store at a fresh file and clears the alert
// secrets from the environment.
func alertsStore(t *testing.T) {
	t.Helper()
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	for _, v := range []string{"CARGOSHIP_SLACK_WEBHOOK_URL", "CARGOSHIP_WEBHOOK_URL", "CARGOSHIP_SMTP_PASSWORD"} {
		t.Setenv(v, "")
	}
}

// webhookServer counts the alerts it receives.
func webhookServer(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/hooks/cargoship-test", &n
}

// TestAlertsTest_FailsWhenNothingIsDelivered pins #1461: `alerts test`
// reported "Test alert sent successfully" with nothing delivered. A disabled
// channel and one with no URL (the Slack and webhook URLs are never stored)
// were skipped without a word. It now fails, naming each enabled channel it
// couldn't try and why, and on success names the channels that delivered.
func TestAlertsTest_FailsWhenNothingIsDelivered(t *testing.T) {
	t.Run("no channel enabled", func(t *testing.T) {
		alertsStore(t)
		out, err := runAlerts(t, "test")
		require.Error(t, err, out)
		assert.Contains(t, err.Error(), "no alert channel is enabled")
		assert.NotContains(t, out, "successfully")
	})
	t.Run("the channel asked for isn't enabled", func(t *testing.T) {
		alertsStore(t)
		out, err := runAlerts(t, "test", "--channel", "webhook")
		require.Error(t, err, out)
		assert.Contains(t, err.Error(), "webhook is not enabled")
	})
	t.Run("slack enabled, its URL not in this process", func(t *testing.T) {
		alertsStore(t)
		t.Setenv("CARGOSHIP_SLACK_WEBHOOK_URL", "https://hooks.example.com/services/T0/B0/cargoship-test")
		_, err := runAlerts(t, "configure", "slack", "--webhook-url", "https://hooks.example.com/services/T0/B0/cargoship-test")
		require.NoError(t, err)
		t.Setenv("CARGOSHIP_SLACK_WEBHOOK_URL", "")

		out, err := runAlerts(t, "test")
		require.Error(t, err, out)
		assert.Contains(t, err.Error(), "slack: enabled with no webhook URL")
		assert.Contains(t, err.Error(), "CARGOSHIP_SLACK_WEBHOOK_URL")
	})
	t.Run("webhook delivers", func(t *testing.T) {
		alertsStore(t)
		url, received := webhookServer(t)
		t.Setenv("CARGOSHIP_WEBHOOK_URL", url)
		_, err := runAlerts(t, "configure", "webhook", "--webhook-url", url)
		require.NoError(t, err)

		out, err := runAlerts(t, "test")
		require.NoError(t, err, out)
		assert.Contains(t, out, "Test alert delivered on: webhook")
		assert.Equal(t, int32(1), received.Load())
	})
	t.Run("webhook delivers, slack can't be tried", func(t *testing.T) {
		alertsStore(t)
		url, received := webhookServer(t)
		t.Setenv("CARGOSHIP_WEBHOOK_URL", url)
		t.Setenv("CARGOSHIP_SLACK_WEBHOOK_URL", "https://hooks.example.com/services/T0/B0/cargoship-test")
		_, err := runAlerts(t, "configure", "webhook", "--webhook-url", url)
		require.NoError(t, err)
		_, err = runAlerts(t, "configure", "slack", "--webhook-url", "https://hooks.example.com/services/T0/B0/cargoship-test")
		require.NoError(t, err)
		t.Setenv("CARGOSHIP_SLACK_WEBHOOK_URL", "")

		out, err := runAlerts(t, "test")
		require.Error(t, err, out)
		assert.Contains(t, err.Error(), "delivered on webhook, but slack: enabled with no webhook URL")
		assert.Equal(t, int32(1), received.Load())
	})
}

// TestAlertsConfigure_AfterSlackOtherSavesWork pins #1461: Slack's URL is
// never stored, so once Slack was configured every later save in a process
// without CARGOSHIP_SLACK_WEBHOOK_URL failed validation, after "✅
// configured" had printed: configuring email, or disabling another channel.
func TestAlertsConfigure_AfterSlackOtherSavesWork(t *testing.T) {
	alertsStore(t)
	t.Setenv("CARGOSHIP_SLACK_WEBHOOK_URL", "https://hooks.example.com/services/T0/B0/cargoship-test")
	_, err := runAlerts(t, "configure", "slack", "--webhook-url", "https://hooks.example.com/services/T0/B0/cargoship-test")
	require.NoError(t, err)
	t.Setenv("CARGOSHIP_SLACK_WEBHOOK_URL", "")

	out, err := runAlerts(t, "configure", "email", "--smtp-host", "smtp.example.com",
		"--smtp-from", "cargoship@example.com", "--recipients", "ops@example.com")
	require.NoError(t, err, out)
	assert.Contains(t, out, "✅ Email notifications configured")

	out, err = runAlerts(t, "disable", "email")
	require.NoError(t, err, out)
}

// TestAlertsConfigure_PrintsOnlyOnceSaved: "✅ configured" printed before the
// save, so a save that failed still reported success first (#1461).
func TestAlertsConfigure_PrintsOnlyOnceSaved(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory the test can't write")
	}
	alertsStore(t)
	dir := filepath.Join(t.TempDir(), "ro")
	require.NoError(t, os.Mkdir(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(dir, "budgets.json"))

	out, err := runAlerts(t, "configure", "cloudwatch", "--namespace", "CargoShip/Test")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "failed to save alert configuration")
	assert.NotContains(t, out, "✅", "nothing was configured")
}

// TestAlertsConfigure_WebhookURLRedacted: `alerts configure webhook` printed
// the whole URL, userinfo and query token included (#1461).
func TestAlertsConfigure_WebhookURLRedacted(t *testing.T) {
	alertsStore(t)
	out, err := runAlerts(t, "configure", "webhook", "--webhook-url",
		"https://cargoship:USERSECRET@hooks.example.com/PATHSECRET?token=QUERYSECRET")
	require.NoError(t, err, out)
	assert.Contains(t, out, "https://hooks.example.com")
	for _, s := range []string{"USERSECRET", "PATHSECRET", "QUERYSECRET"} {
		assert.NotContains(t, out, s)
	}
}
