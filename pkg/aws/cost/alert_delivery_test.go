package cost

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// TestNotifierSend_ReportsDeliveredAndSkipped: send names the channels that
// delivered and why each enabled one that didn't wasn't tried (#1461).
func TestNotifierSend_ReportsDeliveredAndSkipped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(srv.Close)

	cfg := DefaultBudgetAlertConfig()
	cfg.WebhookEnabled, cfg.WebhookURL, cfg.WebhookTimeout = true, srv.URL+"/hook", time.Second
	cfg.SlackEnabled = true // no URL
	cfg.EmailEnabled = true // no SMTP host
	n := NewBudgetAlertNotifier(cfg, aws.Config{})

	delivered, skipped, err := n.send(context.Background(), testAlert())
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if strings.Join(delivered, ",") != "webhook" {
		t.Errorf("delivered = %v, want [webhook]", delivered)
	}
	want := []string{"email: enabled with no SMTP host or no recipients", "slack: enabled with no webhook URL"}
	if len(skipped) != len(want) {
		t.Fatalf("skipped = %q, want %d entries", skipped, len(want))
	}
	for i, w := range want {
		if !strings.HasPrefix(skipped[i], w) {
			t.Errorf("skipped[%d] = %q, want prefix %q", i, skipped[i], w)
		}
	}

	delivered, skipped, err = n.send(context.Background(), testAlert())
	if err != nil {
		t.Fatalf("second send: %v", err)
	}
	if len(delivered) != 0 || !strings.Contains(strings.Join(skipped, ";"), "webhook: delivered within the cooldown period") {
		t.Errorf("second send: delivered %v, skipped %q; want the webhook in its cooldown", delivered, skipped)
	}
}

// TestSendTestAlert_NothingDeliveredIsAnError pins #1461 at the manager:
// SendTestAlert returned nil with nothing delivered.
func TestSendTestAlert_NothingDeliveredIsAnError(t *testing.T) {
	t.Setenv("CARGOSHIP_SLACK_WEBHOOK_URL", "")
	m := newAlertTestManager(t, filepath.Join(t.TempDir(), "b.json"))
	_, err := m.SendTestAlert(context.Background(), testAlert(), "")
	if !errors.Is(err, ErrTestAlertNotDelivered) || !strings.Contains(err.Error(), "no alert channel is enabled") {
		t.Fatalf("err = %v, want ErrTestAlertNotDelivered: no alert channel is enabled", err)
	}
	cfg := DefaultBudgetAlertConfig()
	cfg.Enabled = false
	cfg.CloudWatchEnabled = true
	if err := m.UpdateAlertConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SendTestAlert(context.Background(), testAlert(), ""); !errors.Is(err, ErrTestAlertNotDelivered) ||
		!strings.Contains(err.Error(), "alerts are disabled") {
		t.Fatalf("err = %v, want ErrTestAlertNotDelivered: alerts are disabled", err)
	}
}

// TestUpdateAlertConfig_StoredSlackDoesNotBlockOtherSaves pins #1461: with
// Slack already enabled in the store, a save without its URL in the process
// is accepted; turning Slack on without one is still refused.
func TestUpdateAlertConfig_StoredSlackDoesNotBlockOtherSaves(t *testing.T) {
	store := filepath.Join(t.TempDir(), "b.json")
	t.Setenv("CARGOSHIP_SLACK_WEBHOOK_URL", "https://hooks.example.com/services/cargoship-test")
	cfg := DefaultBudgetAlertConfig()
	cfg.SlackEnabled = true
	if err := newAlertTestManager(t, store).UpdateAlertConfig(cfg); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CARGOSHIP_SLACK_WEBHOOK_URL", "")
	m := newAlertTestManager(t, store)
	next := m.GetAlertConfig()
	next.CloudWatchEnabled = true
	if err := m.UpdateAlertConfig(next); err != nil {
		t.Fatalf("a save with Slack already on was refused: %v", err)
	}

	fresh := newAlertTestManager(t, filepath.Join(t.TempDir(), "c.json"))
	if err := fresh.UpdateAlertConfig(cfg); err == nil {
		t.Fatal("turning Slack on with no URL must still be refused")
	}
}
