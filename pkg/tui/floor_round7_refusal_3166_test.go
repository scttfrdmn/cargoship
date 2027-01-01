package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestDashboard_TheFleetViewShowsAHeartbeatRefusalInFull pins #3166 review
// round 7, rule E, for the Fleet view: its Status column cuts a cell to 24
// characters, so a writer whose heartbeat the format floor refused showed
// neither the floor nor the way on. The refusal, with the way on from it,
// is shown in full under the table (WriterSummary.Refusal), and a writer
// whose heartbeat was read shows no such line.
func TestDashboard_TheFleetViewShowsAHeartbeatRefusalInFull(t *testing.T) {
	refusal := "heartbeat s3://b/p/writers/old/status.json: " + floor.Message + "; upgrade writer old's agent to " +
		"v0.58.0 or later, and its next heartbeat carries the floor"
	d := NewDashboard(context.Background(), nil, fakeInventory{}, fakeAnalyzer{}, fakeFleet{}, "s3://b/p",
		DashboardFleet, time.Second, nil)
	d.Update(dataMsg{writers: []WriterSummary{
		{WriterID: "new", Hostname: "h1", Healthy: true, Sources: 1, UpdatedAt: time.Now()},
		{WriterID: "old", LastError: "floor: upgrade its agent", Refusal: refusal},
	}})
	out := d.View()
	if !strings.Contains(out, refusal) {
		t.Errorf("the Fleet view doesn't show the refusal in full:\n%s", out)
	}
	if !strings.Contains(out, "floor: upgrade its agent") {
		t.Errorf("the Status cell is cut:\n%s", out)
	}
	if n := strings.Count(out, "heartbeat s3://"); n != 1 {
		t.Errorf("%d refusal lines, want the one writer's:\n%s", n, out)
	}
}
