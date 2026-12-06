//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// lockedBuffer is a bytes.Buffer the agent's logger and the test can share.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// startAgent runs `ghostship run --config-url` as a daemon, not --once, until
// the returned stop is called, and returns its log.
func (f *fleetPull) startAgent(t *testing.T, writerID string, extra ...string) (log *lockedBuffer, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	log = &lockedBuffer{}
	c := NewGhostshipCmd()
	c.SetOut(log)
	c.SetErr(log)
	c.SetArgs(append([]string{"run", "--config-url", "s3://" + f.e.bucket + "/" + f.base, "--public-key", f.pub,
		"--writer-id", writerID, "--ignore-budget", "--region", testRegion,
		"--manifest-cache-dir", t.TempDir(), "--config-baseline-dir", f.baselineDir}, extra...))
	done := make(chan error, 1)
	go func() { done <- c.ExecuteContext(ctx) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				require.NoError(t, err, log.String())
			case <-time.After(30 * time.Second):
				t.Errorf("the agent did not stop:\n%s", log.String())
			}
		})
	}
	t.Cleanup(stop)
	return log, stop
}

// waitFor waits up to 30s for cond, then fails the test with what.
func waitFor(t *testing.T, log *lockedBuffer, what string, cond func(log string) bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond(log.String()) {
		if time.Now().After(deadline) {
			t.Fatalf("the agent never %s:\n%s", what, log.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// hasStatus reports whether writerID's heartbeat exists.
func (f *fleetPull) hasStatus(t *testing.T, writerID string) bool {
	t.Helper()
	_, err := f.e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(f.e.bucket),
		Key: aws.String(fleet.StatusKey("writers/" + writerID))})
	return err == nil
}

// cycleLine is logged once per source per cycle with no changes.
const cycleLine = "no changes; nothing to back up"

// scanIntervalConfig is a signed config for writer w1 backing up src, cycling
// every scan.
func scanIntervalConfig(version int, bucket, src, scan string) string {
	return fmt.Sprintf("id: w1\nversion: %d\ns3_config:\n  bucket: %s\nwatch_paths:\n  - path: %s\nscan_interval: %s\n",
		version, bucket, src, scan)
}

// TestGhostshipRun_AdoptedScanIntervalReArmsTheTimer pins #1612's refresh
// half: a config adopted on refresh with a new scan_interval used to wait for
// a restart, because the loop's ticker was armed once at startup. The cycle
// that adopts the config now re-arms it, so the next cycle comes on the new
// interval.
func TestGhostshipRun_AdoptedScanIntervalReArmsTheTimer(t *testing.T) {
	f := newFleetPull(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o600))
	// Signed directly: sign-config refuses a scan_interval under a minute.
	f.publishSignedBeforeStrictKeys(t, "w1", scanIntervalConfig(1, f.e.bucket, src, "300ms"))

	allowShortIntervals(t)
	log, stop := f.startAgent(t, "w1", "--min-interval", "100ms") // below the 1m floor, for the test
	waitFor(t, log, "backed up", func(s string) bool { return strings.Contains(s, "backup cycle complete") })

	// v2 cycles hourly, so the cycle that adopts it is the last one this test sees.
	f.publish(t, "w1", "w1", scanIntervalConfig(2, f.e.bucket, src, "1h"))
	waitFor(t, log, "adopted v2 and backed up", func(s string) bool {
		i := strings.Index(s, "adopted new config")
		return i >= 0 && strings.Contains(s[i:], cycleLine)
	})
	after := strings.Count(log.String(), cycleLine)
	time.Sleep(1500 * time.Millisecond) // five of v1's intervals
	if n := strings.Count(log.String(), cycleLine) - after; n > 0 {
		t.Errorf("%d cycle(s) ran in 1.5s after the agent adopted scan_interval: 1h; the loop kept v1's 300ms:\n%s", n, log.String())
	}
	stop()
}

// TestGhostshipRun_IntervalOverridingScanIntervalWarns pins #1612's other
// half: --interval wins over a signed scan_interval, as it always has, but it
// now says so, in the log and in the heartbeat, so an operator who signs a
// scan_interval sees why it has no effect. The #1612 review: it is the
// writer's, so it is the heartbeat's config_warning, once. It used to be
// joined into every source's warning (#1561, a problem the last cycle worked
// around), so fleet status showed it as each writer's last error.
func TestGhostshipRun_IntervalOverridingScanIntervalWarns(t *testing.T) {
	f := newFleetPull(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o600))
	f.publish(t, "w1", "w1", scanIntervalConfig(1, f.e.bucket, src, "15m"))

	log, stop := f.startAgent(t, "w1", "--interval", "1h")
	f.waitForStatus(t, log, "w1")
	stop()

	const want = "--interval 1h0m0s overrides the config's scan_interval 15m0s"
	if !strings.Contains(log.String(), want) {
		t.Errorf("the log does not say %q:\n%s", want, log.String())
	}
	hb := f.rawStatus(t, "w1")
	if w, _ := hb["config_warning"].(string); !strings.Contains(w, want) {
		t.Errorf("heartbeat config_warning = %q, want it to say %q", w, want)
	}
	for _, s := range hb["sources"].([]any) {
		if w, _ := s.(map[string]any)["warning"].(string); strings.Contains(w, "--interval") {
			t.Errorf("a source's warning carries the writer's interval warning: %q", w)
		}
	}
	// #1663 review: fleet monitor allows twice the signed scan_interval, not
	// the local --interval, which the heartbeat doesn't report: it would let a
	// box's compose file widen what the operator signed.
	if got, _ := hb["scan_interval_seconds"].(float64); got != 900 {
		t.Errorf("heartbeat scan_interval_seconds = %v, want 900 (the signed 15m)", hb["scan_interval_seconds"])
	}
	if got, ok := hb["cycle_interval_seconds"]; ok {
		t.Errorf("heartbeat cycle_interval_seconds = %v, want none from an agent with a signed config", got)
	}
}

// TestGhostshipRun_FlagModeReportsItsCycle: with no signed config, the
// heartbeat's cycle_interval_seconds is the --interval the agent runs, for
// fleet monitor (#1612), and it has no scan_interval_seconds (#1663 review).
func TestGhostshipRun_FlagModeReportsItsCycle(t *testing.T) {
	e := newUploadEmulator(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o600))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := &lockedBuffer{}
	c := NewGhostshipCmd()
	c.SetOut(log)
	c.SetErr(log)
	c.SetArgs([]string{"run", src, "s3://" + e.bucket + "/nas", "--writer-id", "w1", "--interval", "2h",
		"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", t.TempDir()})
	done := make(chan error, 1)
	go func() { done <- c.ExecuteContext(ctx) }()
	var hb map[string]any
	deadline := time.Now().Add(30 * time.Second)
	for {
		out, err := e.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String("nas/writers/w1/status.json")})
		if err == nil {
			derr := json.NewDecoder(out.Body).Decode(&hb)
			_ = out.Body.Close()
			if derr == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the agent wrote no heartbeat:\n%s", log.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	require.NoError(t, <-done, log.String())
	if got, _ := hb["cycle_interval_seconds"].(float64); got != 7200 {
		t.Errorf("heartbeat cycle_interval_seconds = %v, want 7200 (--interval 2h)", hb["cycle_interval_seconds"])
	}
	if got, ok := hb["scan_interval_seconds"]; ok {
		t.Errorf("heartbeat scan_interval_seconds = %v, want none without a signed config", got)
	}
}

// TestGhostshipRun_ANegativeScanIntervalItAdoptedStillRuns pins the #1612
// review's upgrade case. v0.51 ignored a negative scan_interval, so a fleet
// can have adopted one. The first cut of #1612 refused it in the pulled config
// and in the saved baseline alike, so the agent had no config to fall back to
// and exited, which under `restart: unless-stopped` is a crash loop with no
// backups and no heartbeat. The agent runs it on --interval and says so in
// the heartbeat; validate-config and sign-config still refuse it.
func TestGhostshipRun_ANegativeScanIntervalItAdoptedStillRuns(t *testing.T) {
	f := newFleetPull(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o600))
	// Signed as v0.51's sign-config signed it; this one refuses it.
	f.publishSignedBeforeStrictKeys(t, "w1", scanIntervalConfig(1, f.e.bucket, src, "-5m"))

	// It is adopted and saved as the baseline, as v0.51 did ...
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)
	// ... and the agent restarts on it, with the pulled config and the
	// baseline both at -5m. Its first cycle finds nothing new, and the
	// heartbeat it then writes replaces the --once run's, which has no warning.
	log, stop := f.startAgent(t, "w1")
	const want = "scan_interval -5m0s is negative, so it is ignored"
	deadline := time.Now().Add(30 * time.Second)
	for {
		// The agent is running, so a read can overlap its write of the
		// heartbeat and fail; the next one is retried.
		hb, rerr := f.readRawStatus("w1")
		w, _ := hb["config_warning"].(string)
		if rerr == nil && strings.Contains(w, want) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("heartbeat config_warning = %q (read: %v), want it to say %q\n%s", w, rerr, want, log.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	stop()
}

// TestGhostshipRun_AScanIntervalBelowTheFloorIsRaised pins the #1612 review's
// floor. A pulled config re-arms the timer (#1612), so a signed scan_interval
// of 1ms made the agent cycle back to back: a pull, a listing and a heartbeat
// with no pause, which S3 bills and throttles. An agent that adopts one cycles
// every minute and says so; validate-config and sign-config refuse it.
func TestGhostshipRun_AScanIntervalBelowTheFloorIsRaised(t *testing.T) {
	f := newFleetPull(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o600))
	// Signed directly: sign-config refuses it now.
	f.publishSignedBeforeStrictKeys(t, "w1", scanIntervalConfig(1, f.e.bucket, src, "1ms"))

	log, stop := f.startAgent(t, "w1")
	f.waitForStatus(t, log, "w1")
	time.Sleep(time.Second)
	stop()
	cycles := strings.Count(log.String(), "backup cycle complete") + strings.Count(log.String(), cycleLine)
	if cycles > 1 {
		t.Errorf("%d cycles ran in about a second on scan_interval: 1ms; want the first only:\n%s", cycles, log.String())
	}
	const want = "scan_interval 1ms is below the minimum, 1m0s"
	if w, _ := f.rawStatus(t, "w1")["config_warning"].(string); !strings.Contains(w, want) {
		t.Errorf("heartbeat config_warning = %q, want it to say %q", w, want)
	}
}

// waitForStatus waits for the first cycle and the heartbeat written after it.
func (f *fleetPull) waitForStatus(t *testing.T, log *lockedBuffer, writerID string) {
	t.Helper()
	waitFor(t, log, "backed up", func(s string) bool { return strings.Contains(s, "backup cycle complete") })
	deadline := time.Now().Add(30 * time.Second)
	for !f.hasStatus(t, writerID) {
		if time.Now().After(deadline) {
			t.Fatalf("the agent never wrote its heartbeat:\n%s", log.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// rawStatus is writerID's heartbeat as JSON, with every field it holds, read
// once the agent has stopped.
func (f *fleetPull) rawStatus(t *testing.T, writerID string) map[string]any {
	t.Helper()
	hb, err := f.readRawStatus(writerID)
	require.NoError(t, err)
	return hb
}

// readRawStatus reads writerID's heartbeat as JSON.
func (f *fleetPull) readRawStatus(writerID string) (map[string]any, error) {
	obj, err := f.e.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(f.e.bucket),
		Key: aws.String(fleet.StatusKey("writers/" + writerID))})
	if err != nil {
		return nil, err
	}
	defer func() { _ = obj.Body.Close() }()
	var hb map[string]any
	if err := json.NewDecoder(obj.Body).Decode(&hb); err != nil {
		return nil, err
	}
	return hb, nil
}
