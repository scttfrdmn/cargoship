//go:build integration

package cmd

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestFleetMonitorOnce_StaleWriterFails pins #1045: `fleet monitor --once` is
// for cron, and it exited 0 with a stale writer, so the cron job never failed.
func TestFleetMonitorOnce_StaleWriterFails(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	heartbeat := func(id string, age time.Duration) {
		t.Helper()
		require.NoError(t, fleet.WriteStatus(ctx, e.s3, e.bucket, "nas/writers/"+id, fleet.WriterStatus{
			WriterID: id, Hostname: "host-" + id, UpdatedAt: time.Now().Add(-age),
			Sources: []fleet.SourceStatus{{Path: "/data", OK: true}},
		}, ""))
	}
	monitor := func() (string, error) {
		t.Helper()
		var out bytes.Buffer
		c := NewFleetCmd()
		c.SetArgs([]string{"monitor", "s3://" + e.bucket + "/nas", "--once", "--threshold", "1h", "--region", testRegion})
		c.SetOut(&out)
		c.SetErr(&out)
		c.SilenceUsage = true
		err := c.Execute()
		return out.String(), err
	}

	heartbeat("fresh", time.Minute)
	out, err := monitor()
	require.NoError(t, err, "a fleet with no stale writer must pass: %s", out)

	heartbeat("stale", 3*time.Hour)
	out, err = monitor()
	require.Error(t, err, "monitor --once exited 0 with a stale writer:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Contains(t, err.Error(), "stale")
}
