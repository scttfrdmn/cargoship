//go:build integration

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestGhostshipRun_OneAgentPerWriter pins #1614 item 5 (b): two agents for one
// writer, a cron --once beside a daemon, shared the writer's baseline file,
// and the one on the older config could overwrite the newer baseline the other
// had saved, so a restart accepted that older version again. A second agent
// for the same writer and control prefix now exits 1, naming the host and
// pid of the one that holds the writer's lock (review round 2: as its lock
// file records them). Another writer, with its baseline in the
// same directory, still runs, and once the daemon stops, --once runs too.
func TestGhostshipRun_OneAgentPerWriter(t *testing.T) {
	f := newFleetPull(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o600))
	f.publish(t, "w1", "w1", f.config("w1", 1, "", src))
	f.publish(t, "w2", "w2", f.config("w2", 1, "", src))

	log, stop := f.startAgent(t, "w1")
	f.waitForStatus(t, log, "w1")

	out, err := f.runOnce(t, "w1")
	require.Error(t, err, "a --once for writer w1 ran beside its daemon:\n%s", out)
	assert.Equal(t, 1, ExitCode(err), "a second agent for a writer is an error, not a usage error: %v", err)
	assert.Contains(t, err.Error(), fmt.Sprintf("pid %d", os.Getpid()), "the refusal names the holder's pid")
	if host, hErr := os.Hostname(); hErr == nil {
		assert.Contains(t, err.Error(), fmt.Sprintf("pid %d on host %s, started ", os.Getpid(), host), "and its host and start")
	}

	out, err = f.runOnce(t, "w2")
	require.NoError(t, err, "writer w2 has its own lock:\n%s", out)

	stop()
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, "the lock is released when the daemon stops:\n%s", out)
}

// TestGhostshipRun_ReloadsANewerBaseline pins #1614 item 5 (a) in the agent:
// a baseline saved by another process (one the lock can't see, on another
// host sharing the directory) is newer than the config the daemon runs. The
// daemon's save of the config it pulls is refused, so it doesn't overwrite
// the newer baseline; the next refresh reloads it, refuses the pulled config
// as a rollback below it, and runs the config that baseline holds.
func TestGhostshipRun_ReloadsANewerBaseline(t *testing.T) {
	f := newFleetPull(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o600))
	f.publish(t, "w1", "w1", f.config("w1", 1, "", src))

	allowShortIntervals(t)
	log, stop := f.startAgent(t, "w1", "--interval", "200ms", "--min-interval", "100ms")
	f.waitForStatus(t, log, "w1")

	// Another process adopts version 3 and saves it.
	privPEM, err := os.ReadFile(f.priv)
	require.NoError(t, err)
	priv, err := fleet.LoadConfigPrivateKey(privPEM)
	require.NoError(t, err)
	pubPEM, err := os.ReadFile(f.pub)
	require.NoError(t, err)
	pub, err := fleet.LoadConfigPublicKey(pubPEM)
	require.NoError(t, err)
	control := fleet.ControlLocation(f.e.bucket, fleet.ControlPrefix(f.base, "w1"))
	v3 := []byte(floored(f.config("w1", 3, "", src)))
	store, err := fleet.NewBaselineStore(f.baselineDir)
	require.NoError(t, err)
	require.NoError(t, store.Save(fleet.Baseline{Control: control, WriterID: "w1", Version: 3, Config: v3,
		Signature: fleet.SignBoundConfig(priv, v3, "w1", control)}, pub))

	// The control prefix holds version 2, which the daemon, on 1, would adopt.
	f.publish(t, "w1", "w1", f.config("w1", 2, "", src))
	waitFor(t, log, "ran the reloaded baseline's config", func(s string) bool {
		return strings.Contains(s, "running the config in this writer's reloaded baseline")
	})
	// The refresh logs that at the start of a cycle; the cycle's heartbeat
	// comes at its end.
	deadline := time.Now().Add(30 * time.Second)
	for {
		hb, err := f.readRawStatus("w1")
		if err == nil && hb["config_version"] == float64(3) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no heartbeat with config_version 3 (last: %v, %v):\n%s", hb, err, log.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	stop()

	logs := log.String()
	assert.Contains(t, logs, "superseded by a newer baseline", "the refused save says why")
	assert.Contains(t, logs, "rollback", "version 2 is refused against the reloaded version 3")
	b, err := store.Load(control, "w1", pub)
	require.NoError(t, err)
	assert.Equal(t, 3, b.Version, "the newer baseline is never overwritten")
	hb := f.rawStatus(t, "w1")
	assert.EqualValues(t, 3, hb["config_version"], "the agent runs the reloaded baseline's config")
	assert.Contains(t, hb["config_error"], "rollback", "the heartbeat says the pulled config was refused")
}
