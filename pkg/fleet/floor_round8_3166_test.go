package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
)

// TestHeartbeats_AListOfRefusalsGivesTheWayOnOnce pins #3166 review round
// 8, rule F, for fleet status's and fleet monitor's list of the heartbeats
// the format floor refused: the way on from each one an agent before
// v0.58.0 wrote named its writer, so a fleet of such agents gave the one way
// on once for each writer. It is stated once, after them; each heartbeat,
// which its writer's key names, is named without it.
func TestHeartbeats_AListOfRefusalsGivesTheWayOnOnce(t *testing.T) {
	api := &fakeReadAPI{objects: map[string][]byte{}}
	for _, id := range []string{"w3", "w1", "w2"} {
		old, err := json.Marshal(WriterStatus{WriterID: id, Sources: []SourceStatus{{Path: "/d", OK: true}}})
		if err != nil {
			t.Fatal(err)
		}
		api.commonPrefixes = append(api.commonPrefixes, "nas/writers/"+id+"/")
		api.objects["nas/writers/"+id+"/status.json"] = old
	}
	_, _, err := ListWriterStatuses(context.Background(), api, "bucket", "nas")
	var u *UnreadableHeartbeatsError
	if !errors.As(err, &u) || len(u.Writers) != 3 {
		t.Fatalf("ListWriterStatuses: err = %v, want three writers refused", err)
	}
	msg := err.Error()
	t.Log(msg)
	floortest.AssertEachWayOnOnce(t, msg, "agent to "+floor.Release+" or later")
	if !strings.Contains(msg, "; for each one a release before v0.58.0 wrote: "+HeartbeatWayOn) {
		t.Errorf("the way on isn't stated once after the heartbeats: %s", msg)
	}
	for _, id := range []string{"w1", "w2", "w3"} {
		if !strings.Contains(msg, id+": heartbeat s3://bucket/nas/writers/"+id+"/status.json: "+floor.Message) {
			t.Errorf("writer %s's heartbeat isn't named: %s", id, msg)
		}
	}
}
