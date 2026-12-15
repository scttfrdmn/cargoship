//go:build integration

package cmd

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestFleetMonitorDaemon_AlertsOnAFailedBudgetCheck pins #2352. Without
// --once, a pass whose budget check failed, as when the budget store can't
// be read, only logged it: runLoopEvery drops a pass's error, so budget
// alerts could stop and nobody be told. It is alerted on now, once per
// cooldown, as a failed listing is (#2304), while the fleet itself is healthy.
func TestFleetMonitorDaemon_AlertsOnAFailedBudgetCheck(t *testing.T) {
	e := newUploadEmulator(t)
	hook := monitorWebhook(t)
	e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: "w1", UpdatedAt: time.Now(),
		Sources: []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: time.Now()}}})
	store := os.Getenv("CARGOSHIP_BUDGET_STORE")
	var before int
	// After the first passes, the budget store stops loading.
	corrupt := func() {
		before = len(hook.all())
		require.NoError(t, os.WriteFile(store, []byte("{"), 0o600))
	}
	log := runMonitorDaemon(t, "s3://"+e.bucket+"/nas", "fleet check complete", 3, corrupt, "--threshold", "1h")
	if before != 0 {
		t.Errorf("%d alerts for a healthy fleet with a readable budget store:\n%v", before, hook.all())
	}
	if !strings.Contains(log, "budget monitoring failed") {
		t.Fatalf("no pass failed its budget check, so this tests nothing:\n%s", log)
	}
	got := hook.matching(`"stale_writer"`, "could not check the budgets", "reload budgets")
	if len(got) != 1 {
		t.Errorf("%d alerts for the failed budget check, want 1 (the cooldown holds back the rest):\n%v\n%s",
			len(got), hook.all(), log)
	}
	if strings.Contains(log, "failed to send failed-budget-check alert") {
		t.Errorf("the alert failed to send:\n%s", log)
	}
}
