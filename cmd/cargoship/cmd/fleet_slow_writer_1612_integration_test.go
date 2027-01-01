//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// rawHeartbeat writes body, a JSON object, as writer w1's heartbeat under
// base, as an agent writes it: with the format floor added (#3166), as every
// agent since v0.58.0 writes it.
func (e *uploadEmulator) rawHeartbeat(t *testing.T, base, body string) {
	t.Helper()
	require.True(t, strings.HasPrefix(body, "{"), body)
	body = `{"format_floor":"` + floor.Mark + `",` + body[1:]
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(fleet.StatusKey(pipeline.WriterPrefix(base, "w1"))), Body: bytes.NewReader([]byte(body))})
	require.NoError(t, err)
}

// TestFleetMonitor_ASlowWriterIsJudgedOnItsInterval pins the #1612 review:
// a signed scan_interval now sets the cycle, so a writer signed with
// scan_interval: 6h checks in every 6h, and fleet monitor's default
// --threshold, 2h, called it stale between cycles. The agent reports its
// signed scan_interval in the heartbeat (scan_interval_seconds), and the
// monitor allows a writer twice that when it is longer than --threshold.
func TestFleetMonitor_ASlowWriterIsJudgedOnItsInterval(t *testing.T) {
	e := newUploadEmulator(t)
	url := "s3://" + e.bucket + "/nas"
	beat := func(ago time.Duration) {
		at := time.Now().Add(-ago).UTC().Format(time.RFC3339Nano)
		e.rawHeartbeat(t, "nas", fmt.Sprintf(`{"writer_id":"w1","hostname":"w1","instance_id":"a","cargoship_version":"0.52.0",`+
			`"scan_interval_seconds":21600,"updated_at":%q,"sources":[{"path":"/data","ok":true,"last_success":%q}]}`, at, at))
	}

	beat(3 * time.Hour) // between two 6h cycles
	out, err := e.monitorOnce(t, url, "--threshold", "2h")
	require.NoError(t, err, "a writer that cycles every 6h, 3h after its last cycle, is not stale:\n%s", out)
	require.Contains(t, out, `msg="writer ok" component=fleet-monitor writer_id=w1`)

	beat(13 * time.Hour) // more than two cycles missed
	out, err = e.monitorOnce(t, url, "--threshold", "2h")
	require.Error(t, err, "a writer 13h after its last 6h cycle is stale:\n%s", out)
	require.Contains(t, out, `msg="writer stale" component=fleet-monitor writer_id=w1`)
}

// TestFleetMonitor_LogsAHealthyWritersConfigWarning pins the #1612 review: a
// writer's config_warning (--interval overriding its scan_interval, or a
// scan_interval it can't use) was in fleet status --json only. The monitor
// logs it as it logs a healthy writer's source warning.
func TestFleetMonitor_LogsAHealthyWritersConfigWarning(t *testing.T) {
	e := newUploadEmulator(t)
	const warning = "--interval 1h0m0s overrides the config's scan_interval 15m0s; remove --interval for the config's to apply (#1612)"
	e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: "w1", UpdatedAt: time.Now(), ConfigWarning: warning,
		Sources: []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: time.Now()}}})
	out, err := e.monitorOnce(t, "s3://"+e.bucket+"/nas")
	require.NoError(t, err, out)
	if !strings.Contains(out, `msg="writer ok, but`) || !strings.Contains(out, "overrides the config's scan_interval 15m0s") {
		t.Errorf("the monitor doesn't log the writer's config_warning:\n%s", out)
	}
}

// TestFleetMonitor_AnUnhealthyAlertQuotesTheRuleThatFired pins the #1663
// review: a writer signed with scan_interval: 6h is judged on twice that, so
// a source that last backed up 13h ago is a problem past 12h, not past
// --threshold 2h. The alert quoted "threshold 2h0m0s" all the same. It now
// quotes the 12h the monitor judged the writer on.
func TestFleetMonitor_AnUnhealthyAlertQuotesTheRuleThatFired(t *testing.T) {
	e := newUploadEmulator(t)
	alertsStore(t)
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	hook := srv.URL + "/hooks/cargoship-test"
	t.Setenv("CARGOSHIP_WEBHOOK_URL", hook)
	out, err := runAlerts(t, "configure", "webhook", "--webhook-url", hook)
	require.NoError(t, err, out)

	now := time.Now().UTC()
	e.rawHeartbeat(t, "nas", fmt.Sprintf(`{"writer_id":"w1","hostname":"w1","instance_id":"a","cargoship_version":"0.52.0",`+
		`"scan_interval_seconds":21600,"updated_at":%q,"sources":[{"path":"/data","ok":false,"last_error":"permission denied",`+
		`"last_success":%q}]}`, now.Format(time.RFC3339Nano), now.Add(-13*time.Hour).Format(time.RFC3339Nano)))
	out, err = e.monitorOnce(t, "s3://"+e.bucket+"/nas", "--threshold", "2h")
	require.Error(t, err, "a source with no backup for 13h, on a 6h cycle, is a problem:\n%s", out)
	require.Contains(t, out, `msg="writer unhealthy" component=fleet-monitor writer_id=w1`)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, bodies, 1, "one unhealthy-writer alert:\n%s", out)
	if !strings.Contains(bodies[0], "threshold 12h0m0s") {
		t.Errorf("the alert doesn't quote the 12h the writer was judged on:\n%s", bodies[0])
	}
}
