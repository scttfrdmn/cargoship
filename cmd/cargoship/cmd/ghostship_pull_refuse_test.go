package cmd

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoshipconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/launch"
)

// TestRefusePulledConfig pins #1027's checks against the config a writer runs,
// and #1337's: a different config under a version already adopted is refused.
func TestRefusePulledConfig(t *testing.T) {
	bound := fleet.ConfigSignature{Format: fleet.ConfigSigFormatBound}
	unbound := fleet.ConfigSignature{}
	// mk's raw stands in for the signed bytes: the version and paths, so two
	// configs differ in content exactly when they differ in those.
	mk := func(version int, sig fleet.ConfigSignature, allow bool, paths ...string) *adoptedConfig {
		c := &launch.GhostShipConfig{ID: "box", Version: version, AllowScopeExpansion: allow,
			S3Config: cargoshipconfig.S3Config{Bucket: "b"}}
		for _, p := range paths {
			c.WatchPaths = append(c.WatchPaths, launch.WatchPath{Path: p})
		}
		return &adoptedConfig{cfg: c, signature: sig, raw: fmt.Appendf(nil, "%d %t %v", version, allow, paths)}
	}
	edited := func(a *adoptedConfig) *adoptedConfig {
		a.raw = append(a.raw, " # edited"...)
		return a
	}
	for _, tc := range []struct {
		name       string
		prev, next *adoptedConfig
		want       string // "" = adopt
	}{
		{"first start", nil, mk(1, unbound, false, "/a"), ""},
		{"same version", mk(3, bound, false, "/a"), mk(3, bound, false, "/a"), ""},
		{"same bytes re-signed bound", mk(3, unbound, false, "/a"), mk(3, bound, false, "/a"), ""},
		{"same version, other content", mk(3, bound, false, "/a"), edited(mk(3, bound, false, "/a")), "different config at version 3"},
		{"same version, narrowed", mk(3, bound, false, "/a", "/b"), mk(3, bound, false, "/a"), "sha256 "},
		{"unversioned, edited", mk(0, bound, false, "/a"), edited(mk(0, bound, false, "/a")), "version above 0"},
		{"newer version", mk(3, bound, false, "/a"), mk(4, bound, false, "/a"), ""},
		{"narrowing", mk(3, bound, false, "/a", "/b"), mk(4, bound, false, "/a"), ""},
		{"unbound to bound", mk(3, unbound, false, "/a"), mk(4, bound, false, "/a"), ""},
		{"unbound to unbound", mk(3, unbound, false, "/a"), mk(4, unbound, false, "/a"), ""},
		{"rollback", mk(5, bound, false, "/a"), mk(4, bound, false, "/a"), "version 4"},
		{"unversioned after versioned", mk(5, bound, false, "/a"), mk(0, bound, false, "/a"), "rollback"},
		{"bound to unbound", mk(3, bound, false, "/a"), mk(4, unbound, false, "/a"), "isn't bound"},
		{"unknown format to unbound", mk(3, fleet.ConfigSignature{Format: 9}, false, "/a"), mk(4, unbound, false, "/a"), "isn't bound"},
		{"widening", mk(3, bound, false, "/a"), mk(4, bound, false, "/a", "/b"), "widens scope"},
		{"allowed widening", mk(3, bound, false, "/a"), mk(4, bound, true, "/a", "/b"), ""},
		{"allowed widening, rolled back", mk(5, bound, false, "/a"), mk(4, bound, true, "/a", "/b"), "version 4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := refusePulledConfig(tc.prev.reference(), tc.next)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestRefusePulledConfig_NamesBothDigests: the same-version refusal names
// the adopted and the pulled config by their SHA-256, so an operator can tell
// which file each is.
func TestRefusePulledConfig_NamesBothDigests(t *testing.T) {
	cfg := &launch.GhostShipConfig{ID: "box", Version: 7}
	prev := &adoptedConfig{cfg: cfg, raw: []byte("version: 7\n")}
	next := &adoptedConfig{cfg: cfg, raw: []byte("version: 7\ndescription: x\n")}
	err := refusePulledConfig(prev.reference(), next)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sha256 "+fleet.ConfigDigest(prev.raw))
	assert.Contains(t, err.Error(), "sha256 "+fleet.ConfigDigest(next.raw))
	assert.Contains(t, err.Error(), "version above 7")
}
