package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/launch"
)

// TestConfigPuller_ASaveAnotherProcessTookIsReloaded pins the #2408 review:
// a save refused because another process for the writer saved a baseline
// this one hasn't checked against makes the next cycle reload it, at every
// site that saves. Startup and refresh adopt through adopt; a cycle that pins
// a followed link saves through savePin. Only a newer baseline (#1614) was
// routed to the reload at the pin save, and no test reached that save
// refused for any reason but an unwritable directory. Another config of the
// version, and a bound baseline when the config saved is unbound, are
// reloaded too; an unwritable directory still says to fix it.
func TestConfigPuller_ASaveAnotherProcessTookIsReloaded(t *testing.T) {
	box := func(version int, extra string) []byte {
		return fmt.Appendf(nil, "id: box\nwriter_id: w1\nversion: %d\n%ss3_config:\n  bucket: b\nwatch_paths:\n  - path: /data\n",
			version, extra)
	}
	type config struct {
		version int
		raw     []byte
		bound   bool
	}
	cases := []struct {
		name     string
		saved    *config // what another process saved, if anything
		saving   config
		sentinel error  // what the store refuses with
		instead  string // what adopt's refusal says the saved one is
		reload   bool
	}{
		{"a newer baseline (#1614)", &config{6, box(6, ""), true}, config{5, box(5, ""), true},
			fleet.ErrBaselineSuperseded, "the saved one is newer", true},
		{"another config of the version", &config{5, box(5, ""), true}, config{5, box(5, "description: edited\n"), true},
			fleet.ErrBaselineVersionTaken, "the saved one is another config of version 5", true},
		{"a bound baseline, saving an unbound one", &config{5, box(5, ""), true}, config{5, box(5, ""), false},
			fleet.ErrBaselineBound, "the saved one is signed bound to this writer, and this one isn't", true},
		{"an unwritable directory", nil, config{5, box(5, ""), true}, nil, "with none saved", false},
	}
	for _, site := range []string{"adopt", "savePin"} {
		for _, c := range cases {
			t.Run(site+": "+c.name, func(t *testing.T) {
				f := newBaselineFixture(t)
				sign := func(cfg config) fleet.ConfigSignature {
					if cfg.bound {
						return fleet.SignBoundConfig(f.priv, cfg.raw, "w1", f.p.control())
					}
					return fleet.SignConfigBytes(f.priv, cfg.raw)
				}
				if c.saved != nil {
					require.NoError(t, f.p.store.Save(fleet.Baseline{Control: f.p.control(), WriterID: "w1",
						Version: c.saved.version, Config: c.saved.raw, Signature: sign(*c.saved)}, f.p.pub))
				} else {
					file := filepath.Join(t.TempDir(), "a-file")
					require.NoError(t, os.WriteFile(file, nil, 0o600))
					store, err := fleet.NewBaselineStore(filepath.Join(file, "baseline"))
					require.NoError(t, err)
					f.p.store = store
				}
				a := &adoptedConfig{cfg: &launch.GhostShipConfig{Version: c.saving.version}, raw: c.saving.raw,
					signature: sign(c.saving), rootLinks: rootLinks{"/data": "/srv/data"}}

				var reload bool
				var err error
				if site == "adopt" {
					reload, err = f.p.adopt(a, nil, nil)
					require.Error(t, err)
					assert.Contains(t, err.Error(), "refusing config version 5: could not save it as this writer's baseline")
					assert.Contains(t, err.Error(), c.instead)
				} else {
					reload, err = f.p.savePin(a, "/data", "/srv/data", false)
					require.Error(t, err)
					assert.Contains(t, err.Error(), "could not save the pin of watch path /data to /srv/data")
				}
				assert.Equal(t, c.reload, reload, "whether the next cycle reloads the saved baseline: %v", err)
				if !c.reload {
					assert.Contains(t, err.Error(), "writable by the agent's user")
					return
				}
				assert.ErrorIs(t, err, c.sentinel)
				assert.Contains(t, err.Error(), "The next cycle reloads")
				assert.NotContains(t, err.Error(), "writable", "it is no permission problem")
				b, lErr := f.p.store.Load(f.p.control(), "w1", f.p.pub)
				require.NoError(t, lErr)
				assert.Equal(t, string(c.saved.raw), string(b.Config), "the saved baseline is kept")
				assert.Equal(t, c.saved.version, b.Version)
				assert.True(t, b.Bound(), "and stays bound")
			})
		}
	}
}
