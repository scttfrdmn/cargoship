//go:build integration

package cmd

import (
	"bytes"
	"crypto/ed25519"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// saveBaselineAsAnotherProcess saves raw, signed bound, as writerID's
// baseline, as another agent for the writer (one the lock didn't stop)
// would.
func (f *fleetPull) saveBaselineAsAnotherProcess(t *testing.T, writerID string, version int, raw []byte) {
	t.Helper()
	privPEM, err := os.ReadFile(f.priv)
	require.NoError(t, err)
	priv, err := fleet.LoadConfigPrivateKey(privPEM)
	require.NoError(t, err)
	control := fleet.ControlLocation(f.e.bucket, fleet.ControlPrefix(f.base, writerID))
	store, err := fleet.NewBaselineStore(f.baselineDir)
	require.NoError(t, err)
	require.NoError(t, store.Save(fleet.Baseline{Control: control, WriterID: writerID, Version: version, Config: raw,
		Signature: fleet.SignBoundConfig(priv, raw, writerID, control)}, f.publicKey(t)))
}

// publicKey is the fleet's trusted config key.
func (f *fleetPull) publicKey(t *testing.T) ed25519.PublicKey {
	t.Helper()
	pubPEM, err := os.ReadFile(f.pub)
	require.NoError(t, err)
	pub, err := fleet.LoadConfigPublicKey(pubPEM)
	require.NoError(t, err)
	return pub
}

// savedConfig is the config bytes writerID's saved baseline holds.
func (f *fleetPull) savedConfig(t *testing.T, writerID string) []byte {
	t.Helper()
	store, err := fleet.NewBaselineStore(f.baselineDir)
	require.NoError(t, err)
	b, err := store.Load(fleet.ControlLocation(f.e.bucket, fleet.ControlPrefix(f.base, writerID)), writerID, f.publicKey(t))
	require.NoError(t, err)
	return b.Config
}

// TestGhostshipRun_ASameVersionConfigDoesntReplaceTheSavedOne pins #2408.
// An agent judges a pulled config against the config it runs, and the
// baseline store refused only a lower version than the one saved. So once
// another process (one the lock didn't stop, #1614) had saved version 3, a
// different config published as version 3 passed against the agent's older
// config, replaced the saved one, and was adopted: two configs under one
// version, which #1337 refuses. The store now refuses it too, and the agent
// reloads the saved one and refuses the pulled config against it.
func TestGhostshipRun_ASameVersionConfigDoesntReplaceTheSavedOne(t *testing.T) {
	// The sequence in the issue: the saved version 3 can't run here, so the
	// refresh that reloads it keeps running version 1, and judges the next
	// pull against version 1 again.
	t.Run("after a refused reloaded baseline", func(t *testing.T) {
		path := unparseableConfigHome(t, "")
		f := newFleetPull(t)
		require.NoError(t, os.WriteFile(path, []byte(oldSetupFile(oldSetupClasses...)), 0o600))
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2408\n"})
		f.publish(t, "w1", "w1", f.config("w1", 1, "", src))

		allowShortIntervals(t)
		log, stop := f.startAgent(t, "w1", "--interval", "200ms", "--min-interval", "100ms")
		f.waitForStatus(t, log, "w1")

		// 1. Another process saves version 3, which stores in GLACIER_IR,
		// which the old setup's list in the config file refuses.
		v3 := []byte(strings.Replace(f.config("w1", 3, "", src), "s3_config:\n", "s3_config:\n  storage_class: GLACIER_IR\n", 1))
		f.saveBaselineAsAnotherProcess(t, "w1", 3, v3)
		// 2. Version 2's save finds it; the next refresh reloads it,
		// refuses it, and keeps running version 1.
		f.publish(t, "w1", "w1", f.config("w1", 2, "", src))
		waitFor(t, log, "refused the reloaded baseline", func(s string) bool {
			return strings.Contains(s, "the reloaded baseline (version 3) can't run either")
		})
		// 3. The control prefix then holds another version 3, which can run.
		v3b := f.config("w1", 3, "# cargoship-test 2408: another config under version 3\n", src)
		f.publish(t, "w1", "w1", v3b)

		deadline := time.Now().Add(30 * time.Second)
		for {
			logs := log.String()
			hb, err := f.readRawStatus("w1")
			if err == nil && hb["config_version"] == float64(3) {
				t.Fatalf("the agent adopted the second version 3:\n%s", logs)
			}
			// Both refusals: the save's against the saved version 3, and,
			// once the refresh reloads it, the pull's against it.
			if strings.Contains(logs, "holds a different config at version 3") &&
				strings.Contains(logs, "already adopted a different config at version 3") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("no refusal of the second version 3 (last heartbeat %v, %v):\n%s", hb, err, logs)
			}
			time.Sleep(20 * time.Millisecond)
		}
		stop()

		assert.True(t, bytes.Equal(v3, f.savedConfig(t, "w1")), "the saved version 3 is kept")
		hb := f.rawStatus(t, "w1")
		assert.EqualValues(t, 1, hb["config_version"], "the agent keeps running version 1")
		assert.Contains(t, hb["config_error"], "refusing config version 3", "the heartbeat says why")
	})

	// Without a reload: the agent never saw the saved version 3. Its save is
	// refused, and the next refresh reloads version 3, refuses the pulled one
	// against it, and runs version 3, as a restart would.
	t.Run("a baseline the agent hasn't seen", func(t *testing.T) {
		f := newFleetPull(t)
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2408\n"})
		f.publish(t, "w1", "w1", f.config("w1", 1, "", src))

		allowShortIntervals(t)
		log, stop := f.startAgent(t, "w1", "--interval", "200ms", "--min-interval", "100ms")
		f.waitForStatus(t, log, "w1")

		v3 := []byte(f.config("w1", 3, "", src))
		f.saveBaselineAsAnotherProcess(t, "w1", 3, v3)
		f.publish(t, "w1", "w1", f.config("w1", 3, "# cargoship-test 2408: another config under version 3\n", src))
		waitFor(t, log, "ran the saved version 3", func(s string) bool {
			return strings.Contains(s, "running the config in this writer's reloaded baseline")
		})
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
		assert.Contains(t, logs, "holds a different config at version 3", "the refused save says why")
		assert.Contains(t, logs, "the saved one is another config of version 3", "and what the agent does next")
		assert.Contains(t, logs, "publish the change with a version above 3")
		assert.Contains(t, logs, "already adopted a different config at version 3", "the pull is refused against the saved one")
		assert.True(t, bytes.Equal(v3, f.savedConfig(t, "w1")), "the saved version 3 is kept")
		hb := f.rawStatus(t, "w1")
		assert.Contains(t, hb["config_error"], "already adopted a different config at version 3")
	})
}
