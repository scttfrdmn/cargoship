//go:build integration

package cmd

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// syncedLog is a log the monitor writes and the test reads.
type syncedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *syncedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *syncedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestFleetMonitor_InstanceIDThatComesBackAlerts pins #1613 (item 2). An agent
// draws a new instance_id each time it starts, and nothing read it: one bundle
// run on two boxes (the compose file sets the host name to the writer id, so
// HOST is the same) keeps the writer fresh while either one lives. The
// monitor now remembers each writer's instance ids across passes: a new one
// is a restart, logged; an earlier one coming back means two agents are
// taking turns writing the heartbeat, and the writer is alerted on as
// unhealthy.
func TestFleetMonitor_InstanceIDThatComesBackAlerts(t *testing.T) {
	e := newUploadEmulator(t)
	const a, b = "aaaaaaaa-1111-4111-8111-111111111111", "bbbbbbbb-2222-4222-8222-222222222222"
	beat := func(instance string) {
		e.heartbeat(t, "", fleet.WriterStatus{WriterID: "nas-1", InstanceID: instance, UpdatedAt: time.Now(),
			Sources: []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: time.Now()}}})
	}
	beat(a)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := &syncedLog{}
	c := NewFleetCmd()
	c.SetArgs([]string{"monitor", "s3://" + e.bucket, "--interval", "100ms", "--region", testRegion})
	c.SetOut(log)
	c.SetErr(log)
	c.SilenceUsage, c.SilenceErrors = true, true
	done := make(chan error, 1)
	go func() { done <- c.ExecuteContext(ctx) }()

	passes := func() int { return strings.Count(log.String(), "fleet check complete") }
	waitPass := func() {
		t.Helper()
		n := passes()
		deadline := time.Now().Add(30 * time.Second)
		for passes() < n+2 { // a whole pass after the heartbeat changed
			if time.Now().After(deadline) {
				t.Fatalf("the monitor stopped passing:\n%s", log.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitPass()
	beat(b) // a restart: logged, not alerted on
	waitPass()
	restarted := log.String()
	beat(a) // a: back again, so two agents run as nas-1
	waitPass()
	cancel()
	require.NoError(t, <-done, log.String())

	if !strings.Contains(restarted, "writer restarted") {
		t.Errorf("a new instance_id is not logged as a restart:\n%s", restarted)
	}
	if strings.Contains(restarted, "writer unhealthy") {
		t.Errorf("a restart alone was alerted on:\n%s", restarted)
	}
	if !strings.Contains(log.String(), `msg="writer unhealthy" component=fleet-monitor writer_id=nas-1`) ||
		!strings.Contains(log.String(), "instance_id") {
		t.Errorf("an instance_id that came back was not alerted on:\n%s", log.String())
	}
}
