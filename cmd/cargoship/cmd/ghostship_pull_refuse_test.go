package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoshipconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/launch"
)

// TestRefusePulledConfig pins #1027's checks against the config a writer runs.
func TestRefusePulledConfig(t *testing.T) {
	bound := fleet.ConfigSignature{Format: fleet.ConfigSigFormatBound}
	unbound := fleet.ConfigSignature{}
	mk := func(version int, sig fleet.ConfigSignature, allow bool, paths ...string) *adoptedConfig {
		c := &launch.GhostShipConfig{ID: "box", Version: version, AllowScopeExpansion: allow,
			S3Config: cargoshipconfig.S3Config{Bucket: "b"}}
		for _, p := range paths {
			c.WatchPaths = append(c.WatchPaths, launch.WatchPath{Path: p})
		}
		return &adoptedConfig{cfg: c, signature: sig}
	}
	for _, tc := range []struct {
		name       string
		prev, next *adoptedConfig
		want       string // "" = adopt
	}{
		{"first start", nil, mk(1, unbound, false, "/a"), ""},
		{"same version", mk(3, bound, false, "/a"), mk(3, bound, false, "/a"), ""},
		{"newer version", mk(3, bound, false, "/a"), mk(4, bound, false, "/a"), ""},
		{"narrowing", mk(3, bound, false, "/a", "/b"), mk(4, bound, false, "/a"), ""},
		{"unbound to bound", mk(3, unbound, false, "/a"), mk(4, bound, false, "/a"), ""},
		{"unbound to unbound", mk(3, unbound, false, "/a"), mk(4, unbound, false, "/a"), ""},
		{"rollback", mk(5, bound, false, "/a"), mk(4, bound, false, "/a"), "version 4"},
		{"unversioned after versioned", mk(5, bound, false, "/a"), mk(0, bound, false, "/a"), "rollback"},
		{"bound to unbound", mk(3, bound, false, "/a"), mk(4, unbound, false, "/a"), "isn't bound"},
		{"widening", mk(3, bound, false, "/a"), mk(4, bound, false, "/a", "/b"), "widens scope"},
		{"allowed widening", mk(3, bound, false, "/a"), mk(4, bound, true, "/a", "/b"), ""},
		{"allowed widening, rolled back", mk(5, bound, false, "/a"), mk(4, bound, true, "/a", "/b"), "version 4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := refusePulledConfig(tc.prev, tc.next)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}
