//go:build integration

package cmd

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestGhostshipRun_AKeyRefusalNamesTheAgentsWayToAFullVersion pins #2497. A
// fleet agent run with a signed config that turns on encrypt_manifest under a
// new key is refused onto its plaintext version, whose data is under the
// old key (#2363 review 3), and told to list the old key in the config's
// trust_manifest_keys. Beside that, the refusal offered "(sync --force, or
// an upload without --incremental)" as the way to a full version: other
// commands, run outside the signed config, a bare sync --force without the
// watch path's excludes and encryption. It names the command its refusal
// ends with, the one that stores a full version as the cycle does
// (fleetForceSync), and no other.
func TestGhostshipRun_AKeyRefusalNamesTheAgentsWayToAFullVersion(t *testing.T) {
	f := newFleetPull(t)
	old, next := f.e.newKey(t), f.e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2497 a\n"})
	f.publish(t, "w1", "w1", f.keyConfigSealing2416("w1", 1, old, nil, src, false))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)
	require.Empty(t, encryptedVersions(t, f.e, "writers/w1"), "a plaintext manifest, under OLD")

	touchFile(t, src, "b.txt", "cargoship-test 2497 b\n", time.Now().Add(-time.Hour))
	f.publish(t, "w1", "w1", f.keyConfig2416("w1", 2, next, nil, src))
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, "a cycle onto data under the fleet's old key is refused:\n%s", out)
	require.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	st := f.status(t, "w1")
	require.Len(t, st.Sources, 1)
	const marker = "(the `sync --force` this refusal names in full at its end stores one)"
	for _, s := range []string{err.Error(), st.Sources[0].LastError} {
		t.Log(s)
		assert.Contains(t, s, "list "+old+" in the config's trust_manifest_keys")
		assert.NotContains(t, s, "(sync --force, or an upload without --incremental)")
		at := strings.Index(s, marker)
		require.Positive(t, at, "the refusal points at the agent's way to a full version")
		assert.NotContains(t, s[:at], "sync --force", "no other command comes before it")
		assert.Contains(t, s, "write a full version under "+next+" instead", "under the key its command passes")
		assert.Greater(t, strings.LastIndex(s, composeExec+" cargoship sync --force"), at,
			"the refusal ends with the command it points at")
	}
}
