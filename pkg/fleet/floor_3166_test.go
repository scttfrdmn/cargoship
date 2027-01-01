package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestHeartbeat_RefusedWithoutTheFormatFloor pins #3166 for fleet
// heartbeats: one an agent before v0.58.0 wrote, which carries no format
// floor, is refused with the one message, by ReadWriterStatus and by
// ListWriterStatuses, which reports it as a heartbeat that can't be read,
// so fleet status and fleet monitor fail on it, and not as a silent writer.
// The refusal says nothing of kms:Decrypt, which isn't why. What
// WriteStatus writes carries the floor and reads back.
func TestHeartbeat_RefusedWithoutTheFormatFloor(t *testing.T) {
	ctx := context.Background()
	old, err := json.Marshal(WriterStatus{WriterID: "old", Sources: []SourceStatus{{Path: "/d", OK: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(old), floor.Key) {
		t.Fatalf("a heartbeat as v0.57.0 wrote it carries no %s: %s", floor.Key, old)
	}
	put := &fakePutAPI{}
	if err := WriteStatus(ctx, put, "bucket", "nas/writers/new", WriterStatus{WriterID: "new",
		Sources: []SourceStatus{{Path: "/d", OK: true}}}, ""); err != nil {
		t.Fatal(err)
	}
	api := &fakeReadAPI{
		commonPrefixes: []string{"nas/writers/new/", "nas/writers/old/"},
		objects: map[string][]byte{
			"nas/writers/new/status.json": put.body,
			"nas/writers/old/status.json": old,
		},
	}
	// #3166 review round 5: with the way on from it. Round 6: that alone,
	// once; the floor's message gave a manifest's before it, to restore the
	// heartbeat and upload it again.
	// Round 8, rule F: the way on doesn't name the writer, so a list of
	// many states it once (HeartbeatWayOn).
	want := "heartbeat s3://bucket/nas/writers/old/status.json: written by a release before v0.58.0; " + HeartbeatWayOn

	st, found, err := ReadWriterStatus(ctx, api, "bucket", "nas/writers/new")
	if err != nil || !found || st.Floor != floor.Mark {
		t.Fatalf("ReadWriterStatus of this build's heartbeat = %+v, %v, %v; want it read, with the floor", st, found, err)
	}
	if _, _, err := ReadWriterStatus(ctx, api, "bucket", "nas/writers/old"); !errors.Is(err, floor.ErrBelow) ||
		err.Error() != want {
		t.Errorf("ReadWriterStatus of v0.57.0's heartbeat: err = %v, want %q", err, want)
	}

	got, silent, err := ListWriterStatuses(ctx, api, "bucket", "nas")
	if len(got) != 1 || got[0].WriterID != "new" {
		t.Errorf("read = %+v, want this build's heartbeat alone", got)
	}
	if len(silent) != 0 {
		t.Errorf("silent = %+v: a refused heartbeat isn't a writer that wrote none", silent)
	}
	var u *UnreadableHeartbeatsError
	if !errors.As(err, &u) || len(u.Writers) != 1 || !errors.Is(u.Writers["old"], floor.ErrBelow) ||
		u.Writers["old"].Error() != want {
		t.Fatalf("ListWriterStatuses: err = %v, want writer old refused with %q", err, want)
	}
	if msg := err.Error(); strings.Contains(msg, "kms:Decrypt") || !strings.Contains(msg, want) {
		t.Errorf("error %q: want the refusal, and no kms:Decrypt hint", msg)
	}

	api.objects["nas/writers/old/status.json"] = []byte(`{"format_floor":"v0.59","writer_id":"old"}`)
	if _, _, err := ReadWriterStatus(ctx, api, "bucket", "nas/writers/old"); !errors.Is(err, floor.ErrNewer) ||
		!strings.Contains(err.Error(), "heartbeat s3://bucket/nas/writers/old/status.json: ") ||
		!strings.Contains(err.Error(), "upgrade cargoship to read it") || strings.Contains(err.Error(), "agent") {
		t.Errorf("a later floor's heartbeat: err = %v, want floor.ErrNewer, naming it, saying to upgrade cargoship", err)
	}
}
