package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestSilentWriterDetail: the one line fleet status, fleet monitor and the
// alert give a writer with no usable heartbeat (#1342).
func TestSilentWriterDetail(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		s    fleet.SilentWriter
		want string
	}{
		{"first backup", fleet.SilentWriter{LastActivity: now.Add(-5 * time.Minute)},
			"no heartbeat, no backup completed yet, newest object written 5m ago"},
		{"completed backup", fleet.SilentWriter{LastActivity: now.Add(-3 * time.Hour), CompletedBackup: true},
			"no heartbeat, newest object written 3h ago"},
		{"unparseable", fleet.SilentWriter{Unparseable: true, LastActivity: now.Add(-2 * time.Minute)},
			"unparseable heartbeat, newest object written 2m ago"},
		{"not listed", fleet.SilentWriter{ListErr: errors.New("access denied")},
			"no heartbeat; its objects could not be listed: access denied"},
		{"no objects", fleet.SilentWriter{CompletedBackup: true}, "no heartbeat, no objects found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := silentWriterDetail(tt.s, now); got != tt.want {
				t.Errorf("silentWriterDetail = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestFleetStatusRows_JSON: a writer whose heartbeat was read keeps exactly
// the JSON it had before #1342; a silent writer adds heartbeat, last_activity
// and completed_backup (or list_error).
func TestFleetStatusRows_JSON(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	st := fleet.WriterStatus{WriterID: "a", Hostname: "h", UpdatedAt: now, Sources: []fleet.SourceStatus{{Path: "/d", OK: true}}}
	rows := fleetStatusRows([]fleet.WriterStatus{st}, []fleet.SilentWriter{
		{WriterID: "b", LastActivity: now},
		{WriterID: "c", Unparseable: true, ListErr: errors.New("denied")},
	})
	got, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(got, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 3 {
		t.Fatalf("rows = %s", got)
	}

	before, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if first, _ := json.Marshal(rows[0]); string(first) != string(before) {
		t.Errorf("heartbeat row = %s, want it unchanged: %s", first, before)
	}
	if b := decoded[1]; b["writer_id"] != "b" || b["heartbeat"] != "missing" || b["completed_backup"] != false || b["last_activity"] != now.Format(time.RFC3339) {
		t.Errorf("silent row = %v", b)
	}
	if c := decoded[2]; c["heartbeat"] != "unparseable" || c["list_error"] != "denied" || c["last_activity"] != nil {
		t.Errorf("unlisted row = %v", c)
	}
}

// TestRenderFleetTable_SilentWriters: writers with no usable heartbeat are
// listed after the others, unhealthy, with the reason.
func TestRenderFleetTable_SilentWriters(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	cmd := NewFleetCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := renderFleetTable(cmd, "s3://b/p", nil, []fleet.SilentWriter{
		{WriterID: "w-new", LastActivity: now.Add(-time.Minute)},
	}, now)
	if err != nil {
		t.Fatalf("renderFleetTable: %v", err)
	}
	s := out.String()
	if strings.Contains(s, "No writers have reported") {
		t.Fatalf("a silent writer is a writer:\n%s", s)
	}
	for _, want := range []string{"w-new", "NO", "no heartbeat, no backup completed yet, newest object written 1m ago"} {
		if !strings.Contains(s, want) {
			t.Errorf("table missing %q:\n%s", want, s)
		}
	}
}
