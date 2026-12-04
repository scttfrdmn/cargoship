package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoshipconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/launch"
)

// TestBuildRunPlan_EmptySourceGuard: the watch path's allow_empty_source and
// max_delete_percent reach the cycle (#1450).
func TestBuildRunPlan_EmptySourceGuard(t *testing.T) {
	cfg := &launch.GhostShipConfig{ID: "box", S3Config: cargoshipconfig.S3Config{Bucket: "b"},
		WatchPaths: []launch.WatchPath{{Path: "/data/inbox", AllowEmptySource: true, MaxDeletePercent: 100}, {Path: "/data/a"}}}
	_, sources, _, err := buildRunPlan(cfg, "", runDefaults{shardCount: 10, shardStrategy: "round-robin"})
	require.NoError(t, err)
	require.Len(t, sources, 2)
	assert.True(t, sources[0].allowEmptySource)
	assert.Equal(t, 100, sources[0].maxDeletePercent)
	assert.False(t, sources[1].allowEmptySource)
	assert.Zero(t, sources[1].maxDeletePercent, "0 is the default cap")
}

// TestGhostshipConfig_EmptySourceKeysAreKnown: the new keys pass #1306's
// unknown-key check and aren't reported as inert (#710), so --strict and
// sign-config accept them.
func TestGhostshipConfig_EmptySourceKeysAreKnown(t *testing.T) {
	raw := []byte("id: box-1\nversion: 1\ns3_config:\n  bucket: my-bucket\nwatch_paths:\n" +
		"  - path: /data/inbox\n    allow_empty_source: true\n    max_delete_percent: 80\n")
	unknown, err := fleet.UnknownKeys(raw, &launch.GhostShipConfig{})
	require.NoError(t, err)
	assert.Empty(t, unknown)
	inert, err := fleet.InertWatchPathKeys(raw)
	require.NoError(t, err)
	assert.Empty(t, inert)

	cfg := writeTypoBox(t, string(raw))
	out, err := runGhostship(t, "validate-config", cfg, "--strict")
	require.NoError(t, err, out)
	assert.Contains(t, out, "OK: config is valid")
	assert.False(t, strings.Contains(out, "unknown key"), out)
}
