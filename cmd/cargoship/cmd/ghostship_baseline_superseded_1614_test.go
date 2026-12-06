package cmd

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/launch"
)

// TestConfigPuller_SaveKeepsANewerBaseline pins #1614 item 5 (a): an agent
// still running an older config saved it over a newer baseline another
// process for the writer had saved since (a daemon on version 5 pinning a
// link after a cron --once adopted version 6), so a restart accepted version
// 5 again. Saving a lower version over a verified baseline is now refused,
// and the newer baseline is kept. The same version, or a higher one, saves.
func TestConfigPuller_SaveKeepsANewerBaseline(t *testing.T) {
	f := newBaselineFixture(t)
	adopted := func(version int) *adoptedConfig {
		raw := []byte(fmt.Sprintf("id: box\nwriter_id: w1\nversion: %d\ns3_config:\n  bucket: b\nwatch_paths:\n  - path: /data\n", version))
		return &adoptedConfig{cfg: &launch.GhostShipConfig{Version: version}, raw: raw,
			signature: fleet.SignBoundConfig(f.priv, raw, "w1", f.p.control())}
	}
	savedVersion := func() int {
		t.Helper()
		b, err := f.p.store.Load(f.p.control(), "w1", f.p.pub)
		require.NoError(t, err)
		return b.Version
	}

	require.NoError(t, f.p.savePins(adopted(6)), "the cron --once adopts version 6")
	err := f.p.savePins(adopted(5))
	require.Error(t, err, "the daemon, still on version 5, saved it over the newer baseline")
	assert.ErrorIs(t, err, fleet.ErrBaselineSuperseded)
	assert.Contains(t, err.Error(), "version 6")
	// The adoption that couldn't save says the agent reloads, not to fix permissions.
	refusal := f.p.unsavedRefusal(5, nil, err).Error()
	assert.Contains(t, refusal, "reloads it first")
	assert.NotContains(t, refusal, "writable")
	assert.Equal(t, 6, savedVersion(), "the newer baseline is kept")

	require.NoError(t, f.p.savePins(adopted(6)), "the same version saves (a new pin)")
	require.NoError(t, f.p.savePins(adopted(7)), "a higher version saves")
	assert.Equal(t, 7, savedVersion())
}
