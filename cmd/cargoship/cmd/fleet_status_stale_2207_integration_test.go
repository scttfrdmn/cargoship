//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestFleetStatus_AStaleWriterIsntHealthy is #2207's repro: a writer whose
// last heartbeat is 30 days old, with every source OK in it, showed HEALTHY
// yes in fleet status, and Healthy in the dashboard, while fleet monitor
// alerted on it as stale. WriterStatus.Healthy read only what the heartbeat
// says. A writer is judged stale as fleet monitor judges it, and a stale one
// is HEALTHY NO (stale); --json says "stale": true, beside the heartbeat as
// before.
func TestFleetStatus_AStaleWriterIsntHealthy(t *testing.T) {
	e := newUploadEmulator(t)
	month := time.Now().Add(-30 * 24 * time.Hour)
	ok := []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: month}}
	e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: "dead", UpdatedAt: month, Sources: ok})
	e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: "live", UpdatedAt: time.Now(),
		Sources: []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: time.Now()}}})
	url := "s3://" + e.bucket + "/nas"

	out, err := e.monitorOnce(t, url)
	require.Error(t, err, "fleet monitor alerts on the stale writer:\n%s", out)
	assert.Contains(t, out, `msg="writer stale"`)
	assert.Contains(t, out, "writer_id=dead")

	status, _, err := runFleetStatus(t, url)
	require.NoError(t, err)
	rows := map[string][]string{}
	for _, l := range strings.Split(status, "\n") {
		if f := strings.Fields(l); len(f) > 0 {
			rows[f[0]] = f
		}
	}
	require.Contains(t, rows, "dead", status)
	assert.Equal(t, []string{"dead", "-", "-", "-", "-", "30d", "NO", "(stale)", "1"}, rows["dead"][:9], status)
	require.Contains(t, rows, "live", status)
	assert.Equal(t, "yes", rows["live"][6], status)

	jsonOut, _, err := runFleetStatus(t, url, "--json")
	require.NoError(t, err)
	var got []map[string]any
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &got), jsonOut)
	stale := map[any]any{}
	for _, r := range got {
		stale[r["writer_id"]] = r["stale"]
	}
	assert.Equal(t, map[any]any{"dead": true, "live": false}, stale, jsonOut)

	// The dashboard's fleet view too.
	ws, err := dashFleet{client: e.s3, bucket: e.bucket, prefix: "nas"}.ListWriters(context.Background())
	require.NoError(t, err)
	healthy := map[string]bool{}
	for _, w := range ws {
		healthy[w.WriterID] = w.Healthy
	}
	assert.Equal(t, map[string]bool{"dead": false, "live": true}, healthy)
}
