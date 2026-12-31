//go:build integration

package cmd

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestGhostshipRun_AStopDuringAConfigPullKeepsTheConfigError pins #3161. A
// stop that lands while a cycle's config pull is in flight ends the pull
// with the agent's context, and its "context canceled" replaced the
// config_error the last pull's refusal had set, in the heartbeat the
// stopped cycle writes. So fleet status showed the stop as the writer's
// config error, and no longer showed the refusal. The pull here is held
// at the emulator until the stop ends it, so the stop always lands in it.
func TestGhostshipRun_AStopDuringAConfigPullKeepsTheConfigError(t *testing.T) {
	f := newFleetPull(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3161\n"})
	f.publish(t, "w1", "w1", f.config("w1", 1, "", src))

	// Once armed, the agent's GET of its config is held until the request
	// ends: the stop cancels it.
	var armed atomic.Bool
	held := make(chan struct{}, 1)
	configKey := fleet.ConfigKey(fleet.ControlPrefix(f.base, "w1"))
	frontEmulator(t, func(w http.ResponseWriter, r *http.Request, forward http.Handler) {
		if armed.Load() && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+configKey) {
			select {
			case held <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			return
		}
		forward.ServeHTTP(w, r)
	})

	allowShortIntervals(t)
	log, stop := f.startAgent(t, "w1", "--interval", "200ms", "--min-interval", "100ms")
	f.waitForStatus(t, log, "w1")

	// Another config under version 1 is refused, and the heartbeat says why.
	f.publish(t, "w1", "w1", f.config("w1", 1, "# cargoship-test 3161: another config under version 1\n", src))
	const refusal = "already adopted a different config at version 1"
	deadline := time.Now().Add(30 * time.Second)
	for {
		hb, err := f.readRawStatus("w1")
		if err == nil && strings.Contains(asString(hb["config_error"]), refusal) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no heartbeat with the refusal (last: %v, %v):\n%s", hb, err, log.String())
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The next pull is held, and the agent stops in it.
	armed.Store(true)
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatalf("the agent never pulled its config again:\n%s", log.String())
	}
	heldAt := time.Now()
	stop()

	hb := f.rawStatus(t, "w1")
	updated, err := time.Parse(time.RFC3339Nano, asString(hb["updated_at"]))
	require.NoError(t, err, "heartbeat %v", hb)
	require.True(t, updated.After(heldAt), "the heartbeat is the stopped cycle's (updated %s, pull held %s):\n%s",
		updated, heldAt, log.String())
	assert.Contains(t, hb["config_error"], refusal, "the stop keeps the last refusal:\n%s", log.String())
	assert.NotContains(t, hb["config_error"], "context canceled", "the stop isn't a config error")
	assert.EqualValues(t, 1, hb["config_version"], "the agent kept running version 1")
}

// asString is v as a string, or "" when it isn't one.
func asString(v any) string {
	s, _ := v.(string)
	return s
}
