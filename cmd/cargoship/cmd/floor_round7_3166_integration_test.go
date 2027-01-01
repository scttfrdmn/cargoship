//go:build integration

package cmd

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/tui"
)

// putV057Heartbeat3166 stores writer id's heartbeat under base as a v0.57.0
// agent wrote it, with no format floor, and returns its key.
func putV057Heartbeat3166(t *testing.T, e *uploadEmulator, base, id string) string {
	t.Helper()
	body := `{"writer_id":"` + id + `","hostname":"host-old","cargoship_version":"0.57.0","updated_at":"` +
		time.Now().UTC().Format(time.RFC3339) + `","sources":[{"path":"/data","ok":true}]}`
	key := fleet.StatusKey(base + "/writers/" + id)
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		Body: bytes.NewReader([]byte(body)), ContentType: aws.String("application/json")})
	require.NoError(t, err)
	return key
}

// dashWriter3166 is the dashboard's summary of writer id among ws.
func dashWriter3166(t *testing.T, ws []tui.WriterSummary, id string) tui.WriterSummary {
	t.Helper()
	for _, w := range ws {
		if w.WriterID == id {
			return w
		}
	}
	t.Fatalf("writer %s isn't listed: %+v", id, ws)
	return tui.WriterSummary{}
}

// TestDashFleet_AHeartbeatTheFloorRefusedSaysSoInItsCell pins #3166 review
// round 7, rule E, for the dashboard's Fleet view: its Status column cuts a
// cell to 24 characters, and a writer whose heartbeat the format floor
// refused showed "heartbeat unreadable: " and the start of the refusal
// there, which is neither the floor nor the way on, and calls a heartbeat
// that was read unreadable. The cell says the floor refused it, with the
// way on, in the column's width.
func TestDashFleet_AHeartbeatTheFloorRefusedSaysSoInItsCell(t *testing.T) {
	e := newUploadEmulator(t)
	putV057Heartbeat3166(t, e, "nas", "old")
	ws, err := dashFleet{client: e.s3, bucket: e.bucket, prefix: "nas"}.ListWriters(context.Background())
	require.NoError(t, err)
	w := dashWriter3166(t, ws, "old")
	assert.Equal(t, "floor: upgrade its agent", w.LastError)
	assert.LessOrEqual(t, len(w.LastError), 24, "the Status column's width")
	assert.False(t, w.Healthy)
}

// TestDataset_AManifestTheFloorRefusedIsNotAnAccessProblem pins #3166
// review round 7, rule E: dataset list, and dataset diff's pick of a
// version, with a manifest under the prefix that a release before v0.58.0
// wrote, gave the way on from it, a manifest's, in its refusal, and then
// told the user to fix access and retry, which does nothing for it. The
// way on they give is for the manifests at hand: to fix access only for one
// the floor didn't refuse.
func TestDataset_AManifestTheFloorRefusedIsNotAnAccessProblem(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "ds3166r7"
	ds, _, v2 := e.twoVersionsNewestUnreadable(t, prefix)
	e.putRawManifest(t, prefix, v2.UploadID, map[string]any{"version": "2.3", "upload_id": v2.UploadID,
		"required_features": []any{}})
	base := "s3://" + e.bucket + "/" + prefix
	for name, args := range map[string][]string{
		"dataset list":            {"list", base},
		"dataset diff, HEAD":      {"diff", base, "--dataset-id", ds, "--from", "1"},
		"dataset diff, its ID":    {"diff", base, "--dataset-id", ds, "--from", "1", "--to", v2.UploadID},
		"dataset diff, its count": {"diff", base, "--dataset-id", ds, "--from", "1", "--to", "2"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runOut(t, NewDatasetCmd(), append(args, "--region", testRegion)...)
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			msg := err.Error()
			assert.Contains(t, msg, floor.Message+"; "+floor.ManifestWayOn, "the way on from it")
			floortest.AssertEachWayOnOnce(t, msg, floor.ManifestWayOn) // #3166 review round 8, rule F
			assert.NotContains(t, msg, "fix access", "an access problem's way on")
		})
	}
}
