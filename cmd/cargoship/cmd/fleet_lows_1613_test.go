package cmd

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestRenderFleetTable_ConfigErrorIsUnhealthy pins #1613 (item 1). A writer
// whose last config pull was refused, and that runs the last config it
// adopted, is what fleet monitor alerts on (#1420), but fleet status showed it
// HEALTHY yes with LAST ERROR "-": the config_error was in --json only.
func TestRenderFleetTable_ConfigErrorIsUnhealthy(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	cmd := NewFleetCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := renderFleetTable(cmd, "s3://b", []fleet.WriterStatus{{
		WriterID: "nas-1", Hostname: "nas-1", ConfigVersion: 4, UpdatedAt: now.Add(-time.Minute),
		ConfigError: "refusing config version 3: below version 4, the one this writer runs (a rollback)",
		Sources:     []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: now.Add(-time.Minute)}},
	}}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("table:\n%s", out.String())
	}
	row := lines[1]
	if f := strings.Fields(row); len(f) < 7 || !slices.Contains(f, "NO") {
		t.Errorf("a writer with a config_error is shown healthy:\n%s", out.String())
	}
	if !strings.Contains(row, "refusing config version 3") {
		t.Errorf("LAST ERROR does not show the config_error:\n%s", out.String())
	}
}

// TestRenderFleetTable_ShowsTheInstance pins #1613 (item 2): instance_id is
// per agent start, and the compose file sets the host name to the writer id,
// so HOST can't tell two boxes running one bundle apart. INSTANCE can.
func TestRenderFleetTable_ShowsTheInstance(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	cmd := NewFleetCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := renderFleetTable(cmd, "s3://b", []fleet.WriterStatus{{
		WriterID: "nas-1", Hostname: "nas-1", InstanceID: "6f1c2a9e-0d4b-4c1e-9a7f-3b2d1e0c9f8a", UpdatedAt: now,
		Sources: []fleet.SourceStatus{{Path: "/data", OK: true}},
	}}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "INSTANCE") || !strings.Contains(out.String(), "6f1c2a9e") {
		t.Errorf("the table doesn't show the writer's instance:\n%s", out.String())
	}
}

// TestInstanceTracker: a new instance id is a restart; an earlier one coming
// back is two agents taking turns (#1613).
func TestInstanceTracker(t *testing.T) {
	tr := instanceTracker{}
	for i, step := range []struct {
		writer, id, previous string
		returned             bool
	}{
		{"w1", "a", "", false},  // first sighting
		{"w1", "a", "", false},  // same agent
		{"w1", "", "", false},   // a heartbeat without one isn't recorded
		{"w2", "x", "", false},  // another writer
		{"w1", "b", "a", false}, // a restart
		{"w1", "b", "", false},
		{"w1", "a", "b", true}, // a came back: two agents
		{"w1", "b", "a", true}, // and they keep alternating
		{"w1", "c", "b", false},
	} {
		previous, returned := tr.observe(step.writer, step.id)
		if previous != step.previous || returned != step.returned {
			t.Errorf("step %d: observe(%s, %q) = %q, %v; want %q, %v", i, step.writer, step.id, previous, returned,
				step.previous, step.returned)
		}
	}
	// The history is bounded.
	for i := range 3 * maxInstanceHistory {
		tr.observe("w3", string(rune('A'+i)))
	}
	if n := len(tr["w3"]); n != maxInstanceHistory {
		t.Errorf("history holds %d ids, want %d", n, maxInstanceHistory)
	}
	if got := instanceProblem("aaaaaaaa-1111", "bbbbbbbb-2222"); !strings.Contains(got, "aaaaaaaa back to bbbbbbbb") ||
		!strings.Contains(got, "two agents") {
		t.Errorf("instanceProblem = %q", got)
	}
}
