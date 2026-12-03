//go:build integration

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGhostshipRun_PulledConfigWithInertWatchPathKeys pins #710 for a deployed
// fleet: a config signed before sign-config refused include_patterns, min_age
// and recursive still verifies and runs, with a warning naming each key, so
// upgrading an agent doesn't stop its backups. Every file is backed up,
// whatever the keys say. Under --strict the agent refuses the config.
func TestGhostshipRun_PulledConfigWithInertWatchPathKeys(t *testing.T) {
	f := newFleetPull(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.pdf": "cargoship-test b\n"})
	cfg := f.config("w1", 1, "", src) +
		"    include_patterns: [\"*.pdf\"]\n" +
		"    min_age: 1h\n" +
		"    recursive: false\n"
	f.publishSignedBeforeStrictKeys(t, "w1", cfg)

	out, err := f.runOnce(t, "w1", "--strict")
	require.Error(t, err, "run --strict adopted a config with unimplemented watch-path keys:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Contains(t, err.Error(), "--strict")
	assert.Contains(t, err.Error(), "watch_paths[0].include_patterns")

	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, "a verified config with unimplemented watch-path keys must still run:\n%s", out)
	for _, want := range []string{
		"watch_paths[0].include_patterns: not implemented (line 8), ignored",
		"watch_paths[0].min_age: not implemented (line 9), ignored",
		"watch_paths[0].recursive: not implemented (line 10), ignored",
	} {
		assert.Contains(t, out, want)
	}
	st := f.status(t, "w1")
	assert.Equal(t, 1, st.ConfigVersion)
	assert.Equal(t, []string{src}, sourcePaths(st))
	require.Len(t, st.Sources, 1)
	assert.Equal(t, int64(2), st.Sources[0].Files, "the agent backs up every file, whatever include_patterns says")
}
