package tui

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
)

// heartbeatWay3166 is pkg/fleet's HeartbeatWayOn, the way on from a
// heartbeat an agent before v0.58.0 wrote.
const heartbeatWay3166 = "upgrade its writer's agent to v0.58.0 or later, and the next heartbeat it writes carries " +
	"the floor"

// refusedWriters3166 are n writers, w01 on, whose heartbeats the format
// floor refused, as pkg/fleet reads them: those of newer a later release's,
// the rest an agent's before v0.58.0. order is the order they come in.
func refusedWriters3166(n int, newer map[int]bool, order []int) []WriterSummary {
	ws := make([]WriterSummary, 0, n)
	for _, i := range order {
		id := fmt.Sprintf("w%02d", i)
		obj := "heartbeat s3://b/p/writers/" + id + "/status.json"
		refusal := floor.WithWay(floor.CheckJSON(obj, []byte(`{"writer_id":"`+id+`"}`)), heartbeatWay3166)
		cell := "floor: upgrade its agent"
		if newer[i] {
			refusal = floor.CheckJSON(obj, []byte(`{"format_floor":"v0.59","writer_id":"`+id+`"}`))
			cell = "floor: upgrade cargoship"
		}
		ws = append(ws, WriterSummary{WriterID: id, LastError: cell, Refusal: refusal})
	}
	return ws
}

// TestDashboard_TheFleetViewCapsAndSortsHeartbeatRefusals pins #3166
// review round 8, item 3: the Fleet view added a line, and a blank one, for
// each writer whose heartbeat the format floor refused, in the order the
// writers came in, which was a map's, so a fleet of agents before v0.58.0
// ran on and changed order on each refresh, and each line gave the way on.
// It names the first five by writer ID, counts the rest, which `cargoship
// fleet status` names, and states each way on once, the same whatever
// order the writers come in.
func TestDashboard_TheFleetViewCapsAndSortsHeartbeatRefusals(t *testing.T) {
	forward, backward := make([]int, 40), make([]int, 40)
	for i := range 40 {
		forward[i], backward[i] = i+1, 40-i
	}
	view := func(ws []WriterSummary) string {
		d := NewDashboard(context.Background(), nil, fakeInventory{}, fakeAnalyzer{}, fakeFleet{}, "s3://b/p",
			DashboardFleet, time.Second, nil)
		d.Update(dataMsg{writers: ws})
		return d.View()
	}
	for _, tc := range []struct {
		name  string
		newer map[int]bool
		ways  []string
	}{
		{"every one an agent's before v0.58.0", nil, []string{heartbeatWay3166}},
		{"two of them a later release's", map[int]bool{3: true, 30: true}, []string{heartbeatWay3166, floor.NewerWayOn}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The table's rows are in the provider's order, which ListWriters
			// sorts; the lines under it are sorted here.
			out := view(refusedWriters3166(40, tc.newer, backward))
			under := func(v string) string { return v[max(0, strings.Index(v, "\n\n  heartbeat s3://")):] }
			if again := view(refusedWriters3166(40, tc.newer, forward)); under(again) != under(out) {
				t.Errorf("the lines under the table depend on the writers' order:\n%s\n---\n%s", out, again)
			}
			if n := strings.Count(out, "heartbeat s3://"); n != 5 {
				t.Errorf("%d refusals named, want 5:\n%s", n, out)
			}
			last := -1
			for i := 1; i <= 5; i++ {
				at := strings.Index(out, fmt.Sprintf("writers/w%02d/status.json", i))
				if at <= last {
					t.Errorf("writer w%02d's refusal isn't named after the one before it:\n%s", i, out)
				}
				last = at
			}
			if !strings.Contains(out, "and 35 more heartbeats the format floor refused, which `cargoship fleet "+
				"status` names") {
				t.Errorf("the rest aren't counted:\n%s", out)
			}
			floortest.AssertEachWayOnOnce(t, out, tc.ways...)
			if strings.Count(out, "\n\n") > 4 {
				t.Errorf("a blank line for each refusal:\n%s", out)
			}
		})
	}
}
