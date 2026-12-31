//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// putHeartbeat stores writer w1's heartbeat under prefix as an agent writes
// it, with one source whose head_upload_id is head ("" leaves it out, as an
// agent before #1561 wrote it).
func putHeartbeat(t *testing.T, e *uploadEmulator, prefix string, updated time.Time, head string) {
	t.Helper()
	putHeartbeatWith(t, e, prefix, updated, head, nil)
}

// putHeartbeatWith is putHeartbeat with the heartbeat's extra fields, such
// as scan_interval_seconds.
func putHeartbeatWith(t *testing.T, e *uploadEmulator, prefix string, updated time.Time, head string, extra map[string]any) {
	t.Helper()
	src := map[string]any{"path": "/share/data", "ok": true, "files": 2, "bytes": 34, "no_changes": false}
	if head != "" {
		src["head_upload_id"] = head
	}
	hb := map[string]any{"writer_id": "w1", "hostname": "nas-1", "instance_id": "i-1",
		"cargoship_version": "0.58.0", "updated_at": updated.UTC(), "sources": []any{src},
		"format_floor": floor.Mark}
	for k, v := range extra {
		hb[k] = v
	}
	body, err := json.Marshal(hb)
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(prefix + "/status.json"), Body: bytes.NewReader(body)})
	require.NoError(t, err)
}

// TestDelete_WarnsWhenAWriterBuildsOnTheUpload pins #1561: `delete` of the
// version a fleet writer is building on said nothing, and the writer's next
// cycle chained to it. The cycle now sees the delete, but the operator should
// still hear that a live writer depends on the upload. A recent heartbeat
// (checked in within fleet monitor's default threshold) naming the upload as
// a source's HEAD gives a warning, in a dry run too; the delete goes ahead.
func TestDelete_WarnsWhenAWriterBuildsOnTheUpload(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "writers/w1"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1)
	id := vs[0].UploadID
	target := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
	const warning = "building on this upload"

	quiet := []struct {
		name    string
		updated time.Time
		head    string
	}{
		{"a heartbeat naming another upload", time.Now(), "20261201-0123456789abcdef"},
		{"a stale heartbeat", time.Now().Add(-3 * time.Hour), id},
		{"a heartbeat from before head_upload_id", time.Now(), ""},
	}
	for _, tc := range quiet {
		t.Run(tc.name, func(t *testing.T) {
			putHeartbeat(t, e, prefix, tc.updated, tc.head)
			out, err := runOut(t, NewDeleteCmd(), target, "--dry-run", "--region", testRegion)
			require.NoError(t, err, out)
			assert.NotContains(t, out, warning)
		})
	}

	// A heartbeat that doesn't parse can't say: delete says that, and goes on.
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(prefix + "/status.json"), Body: bytes.NewReader([]byte("not json"))})
	require.NoError(t, err)
	out, err := runOut(t, NewDeleteCmd(), target, "--dry-run", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Couldn't read writer w1's heartbeat")
	assert.NotContains(t, out, warning)

	putHeartbeat(t, e, prefix, time.Now(), id)
	out, err = runOut(t, NewDeleteCmd(), target, "--dry-run", "--region", testRegion)
	require.NoError(t, err, out)
	t.Log(out)
	assert.Contains(t, out, "Writer w1 (host nas-1)")
	assert.Contains(t, out, warning)
	assert.Contains(t, out, "/share/data")
	assert.Contains(t, out, "Stop the writer")

	out, err = runOut(t, NewDeleteCmd(), target, "--yes", "--region", testRegion)
	require.NoError(t, err, "the warning doesn't refuse the delete: %s", out)
	assert.Contains(t, out, warning)
	assert.Empty(t, deletionTestVersions(t, e, prefix))
}

// TestDelete_WarnsWhenASlowCyclingWriterBuildsOnTheUpload: a writer signed
// with scan_interval: 6h checks in every 6h, so fleet monitor counts it live
// for twice that (WriterStatus.StaleThreshold, #1663). delete judged it by the
// 2h default alone, and said nothing of a writer 3h into its cycle that was
// building on the upload. Twice its cycle on, it is stale, and delete is quiet.
func TestDelete_WarnsWhenASlowCyclingWriterBuildsOnTheUpload(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "writers/w1"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1)
	id := vs[0].UploadID
	target := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
	const warning = "building on this upload"
	cycle := map[string]any{"scan_interval_seconds": int64(6 * time.Hour / time.Second)}

	putHeartbeatWith(t, e, prefix, time.Now().Add(-3*time.Hour), id, cycle)
	out, err := runOut(t, NewDeleteCmd(), target, "--dry-run", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, warning, "a writer 3h into a 6h cycle is live")
	assert.Contains(t, out, "Writer w1 (host nas-1) checked in 3h")

	putHeartbeatWith(t, e, prefix, time.Now().Add(-13*time.Hour), id, cycle)
	out, err = runOut(t, NewDeleteCmd(), target, "--dry-run", "--region", testRegion)
	require.NoError(t, err, out)
	assert.NotContains(t, out, warning, "a writer 13h past a 6h cycle's check-in is stale")
}
