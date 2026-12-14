package cost

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testutil"
)

// TestNotifyWarnedWriter pins #2327's alert: a writer whose last cycle
// warned (amber) goes out as a stale-writer alert of warning severity, with
// the warning, so the channels and the WriterStaleSeconds alarm that catch an
// unhealthy writer catch it too.
func TestNotifyWarnedWriter(t *testing.T) {
	testutil.RequireNoGoroutineLeak(t)
	srv, log := newAlertLog(t)
	mgr := staleWriterWebhookManager(t, srv.URL, time.Hour)

	const detail = "source /data: this cycle left out 2 files that vanished, were replaced or changed while they were read"
	require.NoError(t, mgr.NotifyWarnedWriter(context.Background(), "lab-nas-1", detail, 2*time.Hour))

	log.mu.Lock()
	got := append([]BudgetAlert(nil), log.alerts...)
	log.mu.Unlock()
	require.Len(t, got, 1)
	a := got[0]
	assert.Equal(t, AlertTypeStaleWriter, a.Type)
	assert.Equal(t, SeverityWarning, a.Severity, "amber, not red")
	assert.Equal(t, "lab-nas-1", a.ProjectID)
	assert.Contains(t, a.Description, `writer "lab-nas-1" checks in and is healthy, but its last cycle warned: `+detail)
	assert.Contains(t, a.Recommendation, "snapshot")
	assert.Equal(t, (2 * time.Hour).Seconds(), a.StaleSeconds)
}
