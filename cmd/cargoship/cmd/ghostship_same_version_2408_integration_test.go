//go:build integration

package cmd

import (
	"crypto/ed25519"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// saveBaselineAsAnotherProcess saves raw, with its format floor (#3166), as
// publish uploads it, signed bound, as writerID's baseline, as another agent
// for the writer (one the lock didn't stop) would.
func (f *fleetPull) saveBaselineAsAnotherProcess(t *testing.T, writerID string, version int, raw []byte) {
	t.Helper()
	raw = []byte(floored(string(raw)))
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
		unparseableConfigHome(t, "")
		f := newFleetPull(t)
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2408\n"})
		f.publish(t, "w1", "w1", f.config("w1", 1, "", src))

		allowShortIntervals(t)
		log, stop := f.startAgent(t, "w1", "--interval", "200ms", "--min-interval", "100ms", "--strict")
		f.waitForStatus(t, log, "w1")

		// 1. Another process saves version 3, which sets a key the agent,
		// under --strict, refuses. (It stored in GLACIER_IR, which the old
		// setup's class list in the config file refused, until #3171 refused
		// that list itself.)
		v3 := []byte(f.config("w1", 3, "track_deletes: true\n", src))
		f.saveBaselineAsAnotherProcess(t, "w1", 3, v3)
		// 2. Version 2's save finds it; the next refresh reloads it, finds
		// it can't run, and keeps running version 1.
		f.publish(t, "w1", "w1", f.config("w1", 2, "", src))
		waitFor(t, log, "refused the reloaded baseline", func(s string) bool {
			return strings.Contains(s, "(version 3, saved in") && strings.Contains(s, "track_deletes") &&
				strings.Contains(s, "It can't run, so it isn't a fallback")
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

		assert.Equal(t, floored(string(v3)), string(f.savedConfig(t, "w1")), "the saved version 3 is kept")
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
		assert.Equal(t, floored(string(v3)), string(f.savedConfig(t, "w1")), "the saved version 3 is kept")
		hb := f.rawStatus(t, "w1")
		assert.Contains(t, hb["config_error"], "already adopted a different config at version 3")
	})

	// The #2408 review: the agent runs an unbound version 1, and another
	// process saved version 3 bound. The control prefix holds version 3's
	// bytes with the old format's signature, the sidecar left from before
	// the migration that re-signed them bound. Against version 1 the pulled
	// config passes, and the store saved it, so the writer's baseline was
	// unbound and every later start accepted unbound configs. The store now
	// keeps the bound one, and the agent reloads it and runs it.
	t.Run("an unbound signature of the saved bound version", func(t *testing.T) {
		f := newFleetPull(t)
		src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2408\n"})
		f.publishUnbound(t, "w1", f.config("w1", 1, "", src))

		allowShortIntervals(t)
		log, stop := f.startAgent(t, "w1", "--interval", "200ms", "--min-interval", "100ms")
		f.waitForStatus(t, log, "w1")

		v3 := f.config("w1", 3, "", src)
		f.saveBaselineAsAnotherProcess(t, "w1", 3, []byte(v3))
		f.publishUnbound(t, "w1", v3)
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
		assert.Contains(t, logs, "holds version 3 signed bound to writer", "the refused save says why")
		assert.Contains(t, logs, "the saved one is signed bound to this writer, and this one isn't", "and what the agent does next")
		assert.Contains(t, logs, "its signature isn't bound to this writer and control prefix", "the pull is refused against the saved one")
		store, err := fleet.NewBaselineStore(f.baselineDir)
		require.NoError(t, err)
		b, err := store.Load(fleet.ControlLocation(f.e.bucket, fleet.ControlPrefix(f.base, "w1")), "w1", f.publicKey(t))
		require.NoError(t, err)
		assert.True(t, b.Bound(), "the saved baseline stays bound")
		assert.Equal(t, floored(v3), string(b.Config))
	})
}

// TestGhostshipRun_APinSaveAnotherProcessTookReloads pins the #2408 review at
// the pin save: a cycle that pins a followed link saves the config it runs,
// with the pin, and a save refused because another process for the writer
// saved a baseline this one hasn't checked against makes the next cycle
// reload it. No test reached this save refused for any reason but an
// unwritable directory, and the newer baseline (#1614) was the only one
// routed to the reload: a bound one, where the config the agent runs is
// unbound, was saved over, so the writer's baseline became unbound.
func TestGhostshipRun_APinSaveAnotherProcessTookReloads(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	for _, tc := range []struct {
		name string
		// start publishes the config the agent starts on; another is what
		// another process saves while it runs, and refusal why the pulled
		// config is refused against it once it is reloaded.
		start   func(t *testing.T, f *fleetPull, cfg string)
		another func(f *fleetPull, link string) (version int, raw string)
		refusal string
	}{
		{
			name:  "a bound baseline, where the agent runs an unbound config",
			start: func(t *testing.T, f *fleetPull, cfg string) { f.publishUnbound(t, "w1", cfg) },
			another: func(f *fleetPull, link string) (int, string) {
				return 1, f.linkConfig("w1", 1, "", link, true) // the same bytes, signed bound
			},
			refusal: "its signature isn't bound to this writer and control prefix",
		},
		{
			name:  "a newer baseline (#1614)",
			start: func(t *testing.T, f *fleetPull, cfg string) { f.publish(t, "w1", "w1", cfg) },
			another: func(f *fleetPull, link string) (int, string) {
				return 2, f.linkConfig("w1", 2, "", link, true)
			},
			refusal: "rollback",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFleetPull(t)
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			run42 := filepath.Join(base, "run-42")
			require.NoError(t, os.Mkdir(run42, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(run42, "a.txt"), []byte("cargoship-test 2408 run-42\n"), 0o600))
			// The link doesn't exist yet, so the first cycles pin nothing.
			link := filepath.Join(base, "latest")
			tc.start(t, f, f.linkConfig("w1", 1, "", link, true))

			allowShortIntervals(t)
			log, stop := f.startAgent(t, "w1", "--interval", "200ms", "--min-interval", "100ms")
			waitFor(t, log, "ran a cycle", func(s string) bool { return strings.Contains(s, "sync cycle failed") })

			version, raw := tc.another(f, link)
			f.saveBaselineAsAnotherProcess(t, "w1", version, []byte(raw))
			require.NoError(t, os.Symlink(run42, link))

			waitFor(t, log, "refused the pin save and reloaded the baseline", func(s string) bool {
				return strings.Contains(s, "could not save the pin of watch path "+link) &&
					strings.Contains(s, "The next cycle reloads the saved baseline first") &&
					strings.Contains(s, "running the config in this writer's reloaded baseline")
			})
			// The cycles on the reloaded config pin the link and save it.
			deadline := time.Now().Add(30 * time.Second)
			for f.rootLinksOf(t, "w1")[link] != run42 {
				if time.Now().After(deadline) {
					t.Fatalf("the pin was never saved with the reloaded baseline:\n%s", log.String())
				}
				time.Sleep(20 * time.Millisecond)
			}
			// The heartbeat after that cycle names the version it ran.
			for {
				hb, err := f.readRawStatus("w1")
				if err == nil && hb["config_version"] == float64(version) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("no heartbeat with config_version %d (last: %v, %v):\n%s", version, hb, err, log.String())
				}
				time.Sleep(20 * time.Millisecond)
			}
			stop()

			logs := log.String()
			assert.Contains(t, logs, tc.refusal, "the pulled config is refused against the reloaded baseline")
			assert.NotContains(t, logs, "writable by the agent's user", "the refused pin save is no permission problem")
			store, err := fleet.NewBaselineStore(f.baselineDir)
			require.NoError(t, err)
			b, err := store.Load(fleet.ControlLocation(f.e.bucket, fleet.ControlPrefix(f.base, "w1")), "w1", f.publicKey(t))
			require.NoError(t, err)
			assert.Equal(t, version, b.Version, "the other process's baseline is kept")
			assert.Equal(t, floored(raw), string(b.Config))
			assert.True(t, b.Bound(), "and stays bound")
		})
	}
}
