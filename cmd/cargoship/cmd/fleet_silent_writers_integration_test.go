//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// silentFleet is an emulator fleet under nas/ plus helpers to run the fleet
// commands against it.
type silentFleet struct {
	t *testing.T
	e *uploadEmulator
}

func newSilentFleet(t *testing.T) *silentFleet {
	t.Helper()
	return &silentFleet{t: t, e: newUploadEmulator(t)}
}

// heartbeat writes writer id's status.json, age old.
func (f *silentFleet) heartbeat(id string, age time.Duration) {
	f.t.Helper()
	require.NoError(f.t, fleet.WriteStatus(context.Background(), f.e.s3, f.e.bucket, "nas/writers/"+id, fleet.WriterStatus{
		WriterID: id, Hostname: "host-" + id, UpdatedAt: time.Now().Add(-age),
		Sources: []fleet.SourceStatus{{Path: "/data", OK: true}},
	}, ""))
}

// put stores body at nas/writers/<id>/<rel>.
func (f *silentFleet) put(id, rel, body string) {
	f.t.Helper()
	_, err := f.e.s3.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(f.e.bucket), Key: aws.String("nas/writers/" + id + "/" + rel),
		Body: strings.NewReader(body),
	})
	require.NoError(f.t, err)
}

// run executes `fleet ARGS... s3://bucket/nas` and returns what it wrote.
func (f *silentFleet) run(args ...string) (string, error) {
	f.t.Helper()
	var out bytes.Buffer
	c := NewFleetCmd()
	c.SetArgs(append(args, "s3://"+f.e.bucket+"/nas", "--region", testRegion))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage, c.SilenceErrors = true, true
	err := c.Execute()
	return out.String(), err
}

// statusJSON runs fleet status --json and returns each writer's object by id.
func (f *silentFleet) statusJSON() map[string]map[string]any {
	f.t.Helper()
	var out bytes.Buffer
	c := NewFleetCmd()
	c.SetArgs([]string{"status", "s3://" + f.e.bucket + "/nas", "--region", testRegion, "--json"})
	c.SetOut(&out)
	c.SetErr(&bytes.Buffer{})
	c.SilenceUsage, c.SilenceErrors = true, true
	require.NoError(f.t, c.Execute())
	var rows []map[string]any
	require.NoError(f.t, json.Unmarshal(out.Bytes(), &rows), "status --json: %s", out.String())
	byID := map[string]map[string]any{}
	for _, r := range rows {
		id, _ := r["writer_id"].(string)
		byID[id] = r
	}
	return byID
}

// TestFleet_WriterWithoutHeartbeatIsReported pins #1342: a writer with a
// completed backup under writers/<id>/ but no status.json was skipped, so
// fleet status didn't list it and fleet monitor --once never alerted on it.
func TestFleet_WriterWithoutHeartbeatIsReported(t *testing.T) {
	f := newSilentFleet(t)
	f.heartbeat("w-fresh", time.Minute)
	f.put("w-silent", "uploads/20261201-0a0b0c0d/shard-0/chunk-0.tar.zst", "cargoship-test chunk")
	f.put("w-silent", "uploads/20261201-0a0b0c0d/manifest.json.gz", "cargoship-test manifest")

	out, err := f.run("status")
	require.NoError(t, err, "a writer with no heartbeat is listed, not an error:\n%s", out)
	assert.Contains(t, out, "w-fresh")
	require.Contains(t, out, "w-silent", "fleet status hid the writer with no heartbeat:\n%s", out)
	assert.Contains(t, out, "no heartbeat")

	rows := f.statusJSON()
	require.Contains(t, rows, "w-silent", "fleet status --json hid the writer with no heartbeat")
	assert.Equal(t, "missing", rows["w-silent"]["heartbeat"])
	assert.Equal(t, true, rows["w-silent"]["completed_backup"])
	assert.NotContains(t, rows["w-fresh"], "heartbeat", "a writer whose heartbeat was read keeps its old JSON shape")

	out, err = f.run("monitor", "--once", "--threshold", "1h")
	require.Error(t, err, "fleet monitor --once passed with a writer that has no heartbeat:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Contains(t, err.Error(), "1 of 2 writer(s) stale")
	assert.Contains(t, out, "w-silent")
}

// TestFleet_CorruptHeartbeatIsReported pins #1342 for a status.json that
// doesn't parse: it was skipped like a missing one. It is listed, the other
// writers still are, and fleet monitor --once counts it as stale.
func TestFleet_CorruptHeartbeatIsReported(t *testing.T) {
	f := newSilentFleet(t)
	f.heartbeat("w-fresh", time.Minute)
	f.put("w-corrupt", "status.json", "{not json")

	out, err := f.run("status")
	require.NoError(t, err, "a corrupt heartbeat is listed, not an error:\n%s", out)
	assert.Contains(t, out, "w-fresh", "one corrupt heartbeat must not break the fleet view")
	require.Contains(t, out, "w-corrupt", "fleet status hid the writer with a corrupt heartbeat:\n%s", out)
	assert.Contains(t, out, "unparseable")

	rows := f.statusJSON()
	require.Contains(t, rows, "w-corrupt")
	assert.Equal(t, "unparseable", rows["w-corrupt"]["heartbeat"])

	out, err = f.run("monitor", "--once", "--threshold", "1h")
	require.Error(t, err, "fleet monitor --once passed with a corrupt heartbeat:\n%s", out)
	assert.Contains(t, err.Error(), "1 of 2 writer(s) stale")
}

// TestFleet_NewWriterIsInGraceUntilItsFirstBackup: an agent writes its first
// heartbeat when its first backup cycle ends, so a new writer has data and no
// heartbeat until then. While it has no completed backup and has written an
// object within the threshold, fleet monitor treats it as starting, not
// stale; once its uploads stop for longer than the threshold, it is stale.
func TestFleet_NewWriterIsInGraceUntilItsFirstBackup(t *testing.T) {
	f := newSilentFleet(t)
	f.put("w-new", "uploads/20261202-01020304/shard-0/chunk-0.tar.zst", "cargoship-test chunk")

	out, err := f.run("status")
	require.NoError(t, err, out)
	require.Contains(t, out, "w-new", "fleet status hid the new writer:\n%s", out)
	assert.Contains(t, out, "no heartbeat, no backup completed yet")
	rows := f.statusJSON()
	require.Contains(t, rows, "w-new")
	assert.Equal(t, "missing", rows["w-new"]["heartbeat"])
	assert.Equal(t, false, rows["w-new"]["completed_backup"])
	assert.NotEmpty(t, rows["w-new"]["last_activity"])

	out, err = f.run("monitor", "--once", "--threshold", "1h")
	require.NoError(t, err, "a writer still in its first backup is not stale:\n%s", out)
	assert.Contains(t, out, "first backup in progress")

	out, err = f.run("monitor", "--once", "--threshold", "1ns")
	require.Error(t, err, "a new writer whose uploads stopped past the threshold must be stale:\n%s", out)
	assert.Contains(t, err.Error(), "1 of 1 writer(s) stale")
}
