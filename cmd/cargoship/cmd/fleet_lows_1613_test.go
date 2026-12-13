package cmd

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestShortInstanceID pins the #1613 review: the INSTANCE column cut the
// heartbeat's instance_id at 8 bytes, and a writer sets it. A multi-byte rune
// was split into invalid UTF-8, and control characters (a terminal escape)
// reached the operator's terminal.
func TestShortInstanceID(t *testing.T) {
	for _, tc := range []struct{ id, want string }{
		{"6f1c2a9e-0d4b-4c1e-9a7f-3b2d1e0c9f8a", "6f1c2a9e"},
		{"short", "short"},
		{"", ""},
		{"ééééééééé", "éééééééé"},
		{"€€€€€€€€€", "€€€€€€€€"}, // 3 bytes each: a cut at 8 bytes splits one
		{"\x1b[2J\x1b[31mabcdefghij", "[2J[31ma"},
		{"ab\u202ecdefghij", "abcdefgh"}, // a right-to-left override
	} {
		got := shortInstanceID(tc.id)
		if got != tc.want || !utf8.ValidString(got) {
			t.Errorf("shortInstanceID(%q) = %q, want %q", tc.id, got, tc.want)
		}
	}
}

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
	}}, nil, now, fleet.DefaultStaleThreshold)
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
	}}, nil, now, fleet.DefaultStaleThreshold)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "INSTANCE") || !strings.Contains(out.String(), "6f1c2a9e") {
		t.Errorf("the table doesn't show the writer's instance:\n%s", out.String())
	}
}

// TestInstanceTracker: a new instance id is a restart; an earlier one coming
// back is two agents taking turns (#1613). The #1613 review: that stays a
// problem for the window after the latest return, so the flap a,a,b,b,a,a is
// unhealthy through the a,a tail, not on the flip alone.
func TestInstanceTracker(t *testing.T) {
	const window = time.Hour
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	tr := newInstanceTracker()
	for i, step := range []struct {
		writer, id     string
		at             time.Duration // after t0
		restartedFrom  string
		twoAgents      bool
		problemSaysAgo string
	}{
		{"w1", "a", 0, "", false, ""},                // first sighting
		{"w1", "a", time.Minute, "", false, ""},      // same agent
		{"w1", "", 2 * time.Minute, "", false, ""},   // a heartbeat without one isn't recorded
		{"w2", "x", 3 * time.Minute, "", false, ""},  // another writer
		{"w1", "b", 4 * time.Minute, "a", false, ""}, // a restart
		{"w1", "b", 5 * time.Minute, "", false, ""},
		{"w1", "a", 6 * time.Minute, "", true, ""},               // a came back: two agents
		{"w1", "a", 7 * time.Minute, "", true, "1m ago"},         // a again: b hasn't had its turn
		{"w1", "a", 36 * time.Minute, "", true, "30m ago"},       // still inside the window
		{"w2", "x", 36 * time.Minute, "", false, ""},             // the other writer is fine
		{"w1", "b", 40 * time.Minute, "", true, ""},              // and they keep alternating
		{"w1", "b", 40*time.Minute + window, "", true, "1h ago"}, // the window is inclusive
		{"w1", "b", 41*time.Minute + window, "", false, ""},      // a window with no return
		{"w1", "c", 42*time.Minute + window, "b", false, ""},     // a new id is a restart again
	} {
		restartedFrom, problem := tr.observe(step.writer, step.id, t0.Add(step.at), window)
		if restartedFrom != step.restartedFrom || (problem != "") != step.twoAgents ||
			(step.twoAgents && !strings.Contains(problem, "two agents")) || !strings.Contains(problem, step.problemSaysAgo) {
			t.Errorf("step %d: observe(%s, %q, t0+%s) = %q, %q; want restart from %q, two agents %v", i, step.writer,
				step.id, step.at, restartedFrom, problem, step.restartedFrom, step.twoAgents)
		}
	}
	// The history is bounded.
	for i := range 3 * maxInstanceHistory {
		tr.observe("w3", string(rune('A'+i)), t0, window)
	}
	if n := len(tr.seen["w3"]); n != maxInstanceHistory {
		t.Errorf("history holds %d ids, want %d", n, maxInstanceHistory)
	}
	// A writer the listing no longer names is forgotten, with its return.
	tr.observe("w1", "b", t0.Add(50*time.Minute+window), window)
	tr.retain(map[string]bool{"w2": true})
	if _, ok := tr.seen["w1"]; ok || len(tr.seen) != 1 || len(tr.returned) != 0 {
		t.Errorf("retain kept writers the listing doesn't name: seen %v, returned %v", tr.seen, tr.returned)
	}
	got := instanceProblem(instanceReturn{previous: "aaaaaaaa-1111", id: "bbbbbbbb-2222", at: t0}, t0)
	if !strings.Contains(got, "aaaaaaaa back to bbbbbbbb, which") || !strings.Contains(got, "two agents") {
		t.Errorf("instanceProblem = %q", got)
	}
}

// unprintable is the first rune of s that doesn't print, other than a
// newline, or -1 when there is none.
func unprintable(s string) rune {
	for _, r := range s {
		if r != '\n' && !unicode.IsPrint(r) {
			return r
		}
	}
	return -1
}

// TestFleetOutput_WriterTextIsPrintable pins the #1613 review. LAST ERROR now
// shows the heartbeat's config_error, and the table showed its hostname,
// version, source errors and warnings as the writer wrote them: a writer, or
// whoever holds its key, could put a terminal escape on the operator's
// screen, or in fleet monitor's alert. Characters that don't print are dropped,
// and whitespace becomes a space.
func TestFleetOutput_WriterTextIsPrintable(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	const esc = "\x1b]0;owned\x07\x1b[2J"
	failing := fleet.WriterStatus{
		WriterID: "nas-1", Hostname: "nas" + esc, CargoshipVersion: "0.52.0" + esc, UpdatedAt: now,
		ConfigError: "refused" + esc,
		Sources: []fleet.SourceStatus{
			{Path: "/data" + esc, OK: false, LastError: "open\u202e /data:\npermission denied" + esc},
			{Path: "/home", OK: true, Warning: "the version" + esc + " was gone"},
		},
	}
	configOnly := failing
	configOnly.Sources = []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: now}}
	warnOnly := failing
	warnOnly.ConfigError = ""
	warnOnly.Sources = failing.Sources[1:]

	cmd := NewFleetCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := renderFleetTable(cmd, "s3://b", []fleet.WriterStatus{failing, configOnly, warnOnly}, nil, now, fleet.DefaultStaleThreshold); err != nil {
		t.Fatal(err)
	}
	if r := unprintable(out.String()); r != -1 {
		t.Errorf("the fleet status table has %U:\n%q", r, out.String())
	}
	problems, _ := writerProblems(failing, now, time.Hour)
	texts := map[string]string{
		"writerLastError (failing source)": writerLastError(failing),
		"writerLastError (config_error)":   writerLastError(configOnly),
		"writerLastError (warning)":        writerLastError(warnOnly),
		"firstSourceError":                 firstSourceError(failing.Sources),
		"writerProblems (the alert)":       strings.Join(problems, "; "),
	}
	for what, s := range texts {
		if r := unprintable(s); r != -1 || strings.Contains(s, "\n") {
			t.Errorf("%s has %U: %q", what, r, s)
		}
	}
	if got := writerLastError(failing); got != "open /data: permission denied]0;owned[2J" {
		t.Errorf("writerLastError = %q, want the error with what doesn't print dropped and the newline a space", got)
	}
}

// TestWriterLastError_AFailedSourceWithoutAnError pins the #1613 review: a
// source that failed without a last_error left LAST ERROR to the next thing
// on the list, another source's warning, so a failing writer's only error was
// "warning: ...". It now names the source that failed.
func TestWriterLastError_AFailedSourceWithoutAnError(t *testing.T) {
	st := fleet.WriterStatus{WriterID: "nas-1", Sources: []fleet.SourceStatus{
		{Path: "/home", OK: true, Warning: "the version it built on was gone"},
		{Path: "/data", OK: false},
	}}
	if got, want := writerLastError(st), "source /data failed"; got != want {
		t.Errorf("writerLastError = %q, want %q", got, want)
	}
	if got, want := firstSourceError(st.Sources), "source /data failed"; got != want {
		t.Errorf("firstSourceError (fleet monitor's degraded log) = %q, want %q", got, want)
	}
	// A source's error still comes first, then a refused config pull.
	st.Sources = append(st.Sources, fleet.SourceStatus{Path: "/srv", OK: false, LastError: "disk full"})
	st.ConfigError = "refusing config version 3"
	if got := writerLastError(st); got != "disk full" {
		t.Errorf("writerLastError = %q, want the failing source's error", got)
	}
}

// TestListedWriters: the writers fleet monitor keeps instance ids for are
// those its listing names, heartbeat or not (#1613 review).
func TestListedWriters(t *testing.T) {
	got := listedWriters([]fleet.WriterStatus{{WriterID: "a"}}, []fleet.SilentWriter{{WriterID: "b"}},
		&fleet.UnreadableHeartbeatsError{Writers: map[string]error{"c": nil}})
	if len(got) != 3 || !got["a"] || !got["b"] || !got["c"] {
		t.Errorf("listedWriters = %v, want a, b and c", got)
	}
	if got := listedWriters(nil, nil, nil); len(got) != 0 {
		t.Errorf("listedWriters of an empty listing = %v", got)
	}
}
