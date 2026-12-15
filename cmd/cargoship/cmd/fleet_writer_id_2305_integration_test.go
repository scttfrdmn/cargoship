//go:build integration

package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestFleet_AnInvalidWriterIDIsFlagged pins #2305 against the emulator. A
// writer's id is path.Base of its key's prefix under writers/, and nothing
// checked it, so a heartbeat under writers/w1<LF>X-Injected: yes/ was listed
// as writer "w1<LF>X-Injected: yes", healthy, and the newline reached the
// status table and the alert email's Subject:. No agent can have such an
// id (pipeline.SanitizeWriterID), so it is flagged: listed as a writer with
// no usable heartbeat, its id made printable, and fleet monitor alerts on it
// as stale.
func TestFleet_AnInvalidWriterIDIsFlagged(t *testing.T) {
	e := newUploadEmulator(t)
	const bad = "w1\nX-Injected: yes"
	e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: "ok-1", UpdatedAt: time.Now(),
		Sources: []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: time.Now()}}})
	e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: bad, Hostname: "forged", UpdatedAt: time.Now(),
		Sources: []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: time.Now()}}})
	run := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		c := NewFleetCmd()
		c.SetArgs(append(args, "s3://"+e.bucket+"/nas", "--region", testRegion))
		c.SetOut(&out)
		c.SetErr(&out)
		c.SilenceUsage, c.SilenceErrors = true, true
		err := c.Execute()
		return out.String(), err
	}

	out, err := run("status", "--json")
	require.NoError(t, err, out)
	var rows []map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &rows), out)
	byID := map[string]map[string]any{}
	for _, r := range rows {
		byID[r["writer_id"].(string)] = r
	}
	require.Contains(t, byID, "ok-1", out)
	if _, raw := byID[bad]; raw {
		t.Errorf("the invalid id is listed as a writer, as its key names it:\n%s", out)
	}
	flagged, ok := byID["w1 X-Injected: yes"]
	require.True(t, ok, "the invalid id isn't flagged:\n%s", out)
	assert.Equal(t, "invalid_writer_id", flagged["heartbeat"], out)
	assert.Contains(t, flagged["invalid_writer_id"], `may contain only`, out)
	assert.Equal(t, "", flagged["hostname"], "the heartbeat under an invalid id isn't used:\n%s", out)

	out, err = run("status")
	require.NoError(t, err, out)
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	require.Len(t, lines, 3, "a header and two rows, none split by the id's newline:\n%s", out)
	assert.True(t, strings.HasPrefix(lines[2], "w1 X-Injected: yes "), "%q", lines[2])
	assert.Contains(t, lines[2], "NO", "%q", lines[2])
	assert.Contains(t, lines[2], "not a valid writer id", "%q", lines[2])

	out, err = run("monitor", "--once")
	require.Error(t, err, "fleet monitor --once passed a writer with an invalid id:\n%s", out)
	assert.Contains(t, err.Error(), "1 of 2 writer(s) stale")
}
