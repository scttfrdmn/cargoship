//go:build integration

package cmd

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestFleetMonitor_AlertsOnACycleThatWarned pins #2327. A writer whose last
// cycle left files out (#1766) is amber: its source keeps ok: true with a
// warning, and fleet status shows it HEALTHY yes. The docs said to alert on
// such warnings, but fleet monitor only logged "writer ok, but its last cycle
// warned", sent nothing, and --once exited 0. It now alerts, held by the
// cooldown like its other alerts, and --once exits 1.
func TestFleetMonitor_AlertsOnACycleThatWarned(t *testing.T) {
	e := newUploadEmulator(t)
	hook := monitorWebhook(t)
	const leftOut = "this cycle left out 2 files that vanished, were replaced or changed while they were read " +
		"(a.txt, b.txt); the next cycle stores them as they are then"
	e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: "w1", UpdatedAt: time.Now(), Sources: []fleet.SourceStatus{
		{Path: "/data", OK: true, LastSuccess: time.Now(), Warning: leftOut},
		{Path: "/home", OK: true, LastSuccess: time.Now()},
	}})
	url := "s3://" + e.bucket + "/nas"

	out, err := e.monitorOnce(t, url, "--threshold", "1h")
	require.Error(t, err, "fleet monitor --once passed a writer whose last cycle left files out:\n%s", out)
	require.Equal(t, ExitError, ExitCode(err))
	require.Contains(t, err.Error(), "1 of 1 writer(s) warned")
	got := hook.matching(`"stale_writer"`, `"project_id":"w1"`, "left out 2 files", "/data")
	require.Len(t, got, 1, "one alert for w1's warning:\n%v\n%s", hook.all(), out)

	// The cooldown holds it back, as it holds the monitor's other alerts.
	out, err = e.monitorOnce(t, url, "--threshold", "1h")
	require.Error(t, err, out)
	if n := len(hook.matching(`"project_id":"w1"`)); n != 1 {
		t.Errorf("%d alerts for w1 after a second pass, want 1 (the cooldown):\n%v\n%s", n, hook.all(), out)
	}
	if !strings.Contains(out, `msg="writer warned: its last cycle worked around a problem without failing" component=fleet-monitor writer_id=w1`) {
		t.Errorf("the pass doesn't log the warned writer:\n%s", out)
	}

	// A degraded writer (a source failed its last cycle, but succeeded within
	// the threshold, which isn't alerted on) whose other source warned is
	// alerted on for the warning.
	e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: "w2", UpdatedAt: time.Now(), Sources: []fleet.SourceStatus{
		{Path: "/a", LastError: "transient", LastSuccess: time.Now().Add(-10 * time.Minute)},
		{Path: "/b", OK: true, LastSuccess: time.Now(), Warning: leftOut},
	}})
	out, err = e.monitorOnce(t, url, "--threshold", "1h")
	require.Error(t, err, out)
	require.Contains(t, err.Error(), "2 of 2 writer(s) warned")
	require.Len(t, hook.matching(`"project_id":"w2"`, "source /b: this cycle left out"), 1, "%v\n%s", hook.all(), out)
	require.Contains(t, out, "writer degraded", "w2's failed source is still logged")
}
