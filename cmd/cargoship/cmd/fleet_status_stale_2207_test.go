package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// staleFleet2207 is a writer whose last heartbeat is 30 days old, with every
// source OK in it, one that checked in now, and one 10 hours old that was
// signed for a 6-hour cycle, so its threshold is 12 hours.
func staleFleet2207(now time.Time) []fleet.WriterStatus {
	month := now.Add(-30 * 24 * time.Hour)
	ok := []fleet.SourceStatus{{Path: "/d", OK: true, LastSuccess: month}}
	return []fleet.WriterStatus{
		{WriterID: "dead", UpdatedAt: month, StoredAt: month, Sources: ok},
		{WriterID: "live", UpdatedAt: now, StoredAt: now, Sources: ok},
		{WriterID: "slow", UpdatedAt: now.Add(-10 * time.Hour), ScanIntervalSeconds: 6 * 3600, Sources: ok},
	}
}

// TestRenderFleetTable_StaleWriter pins #2207 in fleet status's table: a
// writer stale as fleet monitor judges it is HEALTHY NO (stale), whatever its
// last heartbeat says; one within its threshold, twice its cycle included,
// is as its heartbeat says. --threshold moves the line.
func TestRenderFleetTable_StaleWriter(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	health := func(threshold time.Duration) map[string]string {
		t.Helper()
		cmd := NewFleetCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		require.NoError(t, renderFleetTable(cmd, "s3://b/p", staleFleet2207(now), nil, now, threshold))
		got := map[string]string{}
		for _, l := range strings.Split(out.String(), "\n")[1:] {
			if f := strings.Fields(l); len(f) > 7 {
				got[f[0]] = f[6]
				if f[7] == "(stale)" {
					got[f[0]] += " " + f[7]
				}
			}
		}
		return got
	}
	assert.Equal(t, map[string]string{"dead": "NO (stale)", "live": "yes", "slow": "yes"}, health(fleet.DefaultStaleThreshold))
	assert.Equal(t, map[string]string{"dead": "yes", "live": "yes", "slow": "yes"}, health(31*24*time.Hour))
}

// TestFleetStatusRows_Stale pins #2207 in fleet status --json: each writer
// whose heartbeat was read says whether it is stale, beside the heartbeat as
// before; a writer with no usable heartbeat has no "stale".
func TestFleetStatusRows_Stale(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	rows := fleetStatusRows(staleFleet2207(now), []fleet.SilentWriter{{WriterID: "quiet"}}, now, fleet.DefaultStaleThreshold)
	raw, err := json.Marshal(rows)
	require.NoError(t, err)
	var got []map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))
	stale := map[any]any{}
	for _, r := range got {
		s, ok := r["stale"]
		if !ok {
			s = "absent"
		}
		stale[r["writer_id"]] = s
	}
	assert.Equal(t, map[any]any{"dead": true, "live": false, "slow": false, "quiet": "absent"}, stale, string(raw))
}

// TestFleetStatus_ThresholdMustBePositive: --threshold is checked as fleet
// monitor's is (#1650), before anything reads S3.
func TestFleetStatus_ThresholdMustBePositive(t *testing.T) {
	for _, v := range []string{"0s", "-1h"} {
		c := NewFleetCmd()
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&out)
		c.SetArgs([]string{"status", "s3://b/p", "--threshold", v})
		c.SilenceUsage, c.SilenceErrors = true, true
		err := c.Execute()
		require.Error(t, err, v)
		assert.True(t, errors.Is(err, ErrUsage), "a usage error: %v", err)
		assert.Contains(t, err.Error(), "--threshold must be positive")
	}
}
