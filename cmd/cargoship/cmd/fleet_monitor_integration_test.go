//go:build integration

package cmd

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestFleetMonitorOnce_StaleWriterFails pins #1045: `fleet monitor --once` is
// for cron, and it exited 0 with a stale writer, so the cron job never failed.
func TestFleetMonitorOnce_StaleWriterFails(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	heartbeat := func(id string, age time.Duration) {
		t.Helper()
		require.NoError(t, fleet.WriteStatus(ctx, e.s3, e.bucket, "nas/writers/"+id, fleet.WriterStatus{
			WriterID: id, Hostname: "host-" + id, UpdatedAt: time.Now().Add(-age),
			Sources: []fleet.SourceStatus{{Path: "/data", OK: true}},
		}, ""))
	}
	monitor := func() (string, error) {
		t.Helper()
		var out bytes.Buffer
		c := NewFleetCmd()
		c.SetArgs([]string{"monitor", "s3://" + e.bucket + "/nas", "--once", "--threshold", "1h", "--region", testRegion})
		c.SetOut(&out)
		c.SetErr(&out)
		c.SilenceUsage = true
		err := c.Execute()
		return out.String(), err
	}

	heartbeat("fresh", time.Minute)
	out, err := monitor()
	require.NoError(t, err, "a fleet with no stale writer must pass: %s", out)

	heartbeat("stale", 3*time.Hour)
	out, err = monitor()
	require.Error(t, err, "monitor --once exited 0 with a stale writer:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Contains(t, err.Error(), "stale")
}

// heartbeatDenyingEndpoint points the CLI at a proxy in front of the emulator
// that answers GetObject of key with the AccessDenied S3 returns when the
// caller has no kms:Decrypt on the object's KMS key.
func heartbeatDenyingEndpoint(t *testing.T, key string) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+key) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
				`<Message>User is not authorized to perform: kms:Decrypt</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// TestFleet_UnreadableHeartbeatIsReported pins the #1212 follow-on: a heartbeat
// stored SSE-KMS under the fleet key can't be read by a control identity without
// kms:Decrypt, and fleet status and fleet monitor dropped every unreadable
// heartbeat silently, so such a fleet looked empty and monitor --once passed.
func TestFleet_UnreadableHeartbeatIsReported(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	for _, id := range []string{"plain", "kms"} {
		require.NoError(t, fleet.WriteStatus(ctx, e.s3, e.bucket, "nas/writers/"+id, fleet.WriterStatus{
			WriterID: id, Hostname: "host-" + id, UpdatedAt: time.Now(),
			Sources: []fleet.SourceStatus{{Path: "/data", OK: true}},
		}, ""))
	}
	heartbeatDenyingEndpoint(t, "nas/writers/kms/status.json")
	run := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		c := NewFleetCmd()
		c.SetArgs(append(args, "s3://"+e.bucket+"/nas", "--region", testRegion))
		c.SetOut(&out)
		c.SetErr(&out)
		c.SilenceUsage, c.SilenceErrors = true, true
		err := c.Execute()
		return out.String(), err
	}

	out, err := run("status")
	require.Error(t, err, "fleet status hid the unreadable heartbeat:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Contains(t, err.Error(), "kms: ")
	assert.Contains(t, err.Error(), "kms:Decrypt")
	assert.Contains(t, out, "plain", "the readable writer is still listed")

	out, err = run("monitor", "--once")
	require.Error(t, err, "fleet monitor --once passed with an unreadable heartbeat:\n%s", out)
	assert.Contains(t, err.Error(), "could not read the heartbeat")
}
