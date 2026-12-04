//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// monitorOnce runs `fleet monitor URL --once ARGS...` against the emulator.
func (e *uploadEmulator) monitorOnce(t *testing.T, url string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := NewFleetCmd()
	c.SetArgs(append([]string{"monitor", url, "--once", "--region", testRegion}, args...))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage, c.SilenceErrors = true, true
	err := c.Execute()
	return out.String(), err
}

// heartbeat writes st as the heartbeat of writer st.WriterID under base.
func (e *uploadEmulator) heartbeat(t *testing.T, base string, st fleet.WriterStatus) {
	t.Helper()
	require.NoError(t, fleet.WriteStatus(context.Background(), e.s3, e.bucket, pipeline.WriterPrefix(base, st.WriterID), st, ""))
}

// TestFleetMonitorOnce_UnhealthyWriterFails is #1420's repro: a fresh
// heartbeat whose only source last succeeded 30 days ago, and that carries a
// config_error, was logged "writer ok ... healthy=false" and --once exited 0.
func TestFleetMonitorOnce_UnhealthyWriterFails(t *testing.T) {
	e := newUploadEmulator(t)
	url := "s3://" + e.bucket + "/nas"
	e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: "ok-1", UpdatedAt: time.Now(),
		Sources: []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: time.Now()}}})
	out, err := e.monitorOnce(t, url, "--threshold", "1h")
	require.NoError(t, err, "a healthy fleet must pass:\n%s", out)
	assert.Contains(t, out, `msg="writer ok" component=fleet-monitor writer_id=ok-1`)

	// A source that failed its last cycle but succeeded within the threshold
	// is degraded: logged, not a failure.
	e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: "blip-1", UpdatedAt: time.Now(),
		Sources: []fleet.SourceStatus{{Path: "/data", LastError: "transient", LastSuccess: time.Now().Add(-10 * time.Minute)}}})
	out, err = e.monitorOnce(t, url, "--threshold", "1h")
	require.NoError(t, err, "a source that succeeded within the threshold must not fail the pass:\n%s", out)
	assert.Contains(t, out, "writer degraded")
	assert.NotContains(t, out, `msg="writer ok" component=fleet-monitor writer_id=blip-1`)

	e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: "sick-1", UpdatedAt: time.Now(), ConfigVersion: 4,
		ConfigError: "refusing config version 3: a rollback",
		Sources:     []fleet.SourceStatus{{Path: "/data", LastError: "permission denied", LastSuccess: time.Now().Add(-30 * 24 * time.Hour)}}})
	out, err = e.monitorOnce(t, url, "--threshold", "1h")
	require.Error(t, err, "monitor --once exited 0 with an unhealthy writer:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Contains(t, err.Error(), "1 of 3 writer(s) unhealthy")
	assert.Contains(t, out, `msg="writer unhealthy" component=fleet-monitor writer_id=sick-1`)
	assert.Contains(t, out, "source /data has had no successful backup for 30d: permission denied")
	assert.Contains(t, out, "refusing config version 3: a rollback")
	assert.NotContains(t, out, `msg="writer ok" component=fleet-monitor writer_id=sick-1`)
}

// TestFleetMonitorOnce_EmptyFleetFails is #1421's repro: a stale heartbeat
// at writers/w1/, the bucket root, where --config-url agents report, and a
// monitor of s3://B/nas. It reported writers=0 stale=0 and exited 0, so a
// cron monitor pointed at the fleet's base URL never alerted.
func TestFleetMonitorOnce_EmptyFleetFails(t *testing.T) {
	e := newUploadEmulator(t)
	e.heartbeat(t, "", fleet.WriterStatus{WriterID: "w1", UpdatedAt: time.Now().Add(-3 * time.Hour),
		Sources: []fleet.SourceStatus{{Path: "/data", OK: true}}})
	root := "s3://" + e.bucket

	out, err := e.monitorOnce(t, root+"/nas", "--threshold", "1h")
	require.Error(t, err, "monitor --once exited 0 finding no writers:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Contains(t, err.Error(), "no writers found")
	assert.Contains(t, out, "cargoship fleet monitor "+root+"\n", "the bucket-root hint, as fleet status prints (#706):\n%s", out)

	out, err = e.monitorOnce(t, root+"/nas", "--threshold", "1h", "--allow-empty")
	require.NoError(t, err, "--allow-empty accepts a fleet with no writers yet:\n%s", out)

	// At the bucket root the stale writer is found.
	out, err = e.monitorOnce(t, root, "--threshold", "1h")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "1 of 1 writer(s) stale")
}

// TestFleetMonitorOnce_FastClockIsUnhealthy is #1418's repro: a heartbeat
// whose updated_at runs 30 days ahead (now-3h+30d) was reported "writer ok
// age=0s" by monitor --once --threshold 1h, and fleet status showed AGE 0s.
// Age now comes from the earlier of updated_at and when S3 stored the
// heartbeat, and a clock that far ahead of S3's is unhealthy.
func TestFleetMonitorOnce_FastClockIsUnhealthy(t *testing.T) {
	e := newUploadEmulator(t)
	e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: "fast-1", UpdatedAt: time.Now().Add(-3*time.Hour + 30*24*time.Hour),
		Sources: []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: time.Now()}}})
	url := "s3://" + e.bucket + "/nas"

	out, err := e.monitorOnce(t, url, "--threshold", "1h")
	require.Error(t, err, "a writer whose clock runs 30 days ahead must not pass:\n%s", out)
	assert.Contains(t, err.Error(), "1 of 1 writer(s) unhealthy")
	assert.Contains(t, out, "its clock is 29d ahead of S3's")
	assert.NotContains(t, out, `msg="writer ok"`)

	status, _, err := runFleetStatus(t, url)
	require.NoError(t, err)
	assert.Contains(t, status, "its clock is 29d ahead of S3's", "fleet status shows the skew:\n%s", status)
	assert.NotContains(t, status, "  yes  ", "a writer with a fast clock isn't healthy:\n%s", status)

	jsonOut, _, err := runFleetStatus(t, url, "--json")
	require.NoError(t, err)
	var rows []map[string]any
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &rows), jsonOut)
	require.Len(t, rows, 1)
	assert.NotEmpty(t, rows[0]["stored_at"], "--json carries when S3 stored the heartbeat")

	// The dashboard's fleet view too.
	ws, err := dashFleet{client: e.s3, bucket: e.bucket, prefix: "nas"}.ListWriters(context.Background())
	require.NoError(t, err)
	require.Len(t, ws, 1)
	assert.False(t, ws[0].Healthy)
	assert.Contains(t, ws[0].LastError, "its clock is 29d ahead of S3's")
	assert.WithinDuration(t, time.Now(), ws[0].UpdatedAt, time.Minute, "the dashboard's age is from when S3 stored it")
}
