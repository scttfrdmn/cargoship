package cmd

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestFleetStatusRows_WrongWriterHeartbeat pins #1592's code item. A
// heartbeat whose writer_id names another writer (#1423) parses, so
// `"heartbeat": "unparseable"` was wrong where the table said "unusable
// heartbeat: it names writer B, not A". It is "wrong_writer_id" now, with the
// id it names. A writer with no usable heartbeat has no updated_at, and the
// row no longer reports the zero time as one.
func TestFleetStatusRows_WrongWriterHeartbeat(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	rows := fleetStatusRows(nil, []fleet.SilentWriter{
		{WriterID: "A", Unparseable: true, WrongWriterID: "B", LastActivity: now},
		{WriterID: "C", Unparseable: true, LastActivity: now},
		{WriterID: "D", LastActivity: now},
	}, now, fleet.DefaultStaleThreshold)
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
	for i, want := range []struct{ heartbeat, names string }{
		{"wrong_writer_id", "B"}, {"unparseable", ""}, {"missing", ""},
	} {
		row := decoded[i]
		if row["heartbeat"] != want.heartbeat {
			t.Errorf("%v: heartbeat = %v, want %q", row["writer_id"], row["heartbeat"], want.heartbeat)
		}
		if names, _ := row["heartbeat_writer_id"].(string); names != want.names {
			t.Errorf("%v: heartbeat_writer_id = %q, want %q", row["writer_id"], names, want.names)
		}
		if at, ok := row["updated_at"]; ok {
			t.Errorf("%v: a writer with no usable heartbeat reports updated_at %v", row["writer_id"], at)
		}
	}
}
