package tui

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestFleetTable_VersionColumn: the dashboard's Fleet view shows each
// writer's cargoship version beside the config version it already showed
// (#706), and every row, the empty-fleet row included, has a cell for it.
func TestFleetTable_VersionColumn(t *testing.T) {
	d := NewDashboard(context.Background(), nil, fakeInventory{}, fakeAnalyzer{}, fakeFleet{}, "s3://b/p", DashboardFleet, time.Second, nil)
	var titles []string
	for _, c := range d.fleetTable.Columns() {
		titles = append(titles, c.Title)
	}
	want := "Writer|Host|Age|Healthy|Src|Version|Cfg|Status"
	if got := strings.Join(titles, "|"); got != want {
		t.Fatalf("fleet columns = %s, want %s", got, want)
	}

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	for _, rows := range [][]WriterSummary{
		nil,
		{{WriterID: "w1", Hostname: "h1", Healthy: true, Sources: 1, ConfigVersion: 4, UpdatedAt: now}},
	} {
		for _, row := range fleetRows(rows, now) {
			if len(row) != len(titles) {
				t.Errorf("row %q has %d cells, want %d", row, len(row), len(titles))
			}
		}
	}

	rows := fleetRows([]WriterSummary{
		{WriterID: "w-old", CargoshipVersion: "0.47.1", ConfigVersion: 6, UpdatedAt: now},
		{WriterID: "w-silent", LastError: "no heartbeat"}, // #1342: nothing known
	}, now)
	if rows[0][5] != "0.47.1" || rows[0][6] != "v6" {
		t.Errorf("version/config not mapped: %q", rows[0])
	}
	if rows[1][5] != "-" {
		t.Errorf("unknown version = %q, want -", rows[1][5])
	}
}
