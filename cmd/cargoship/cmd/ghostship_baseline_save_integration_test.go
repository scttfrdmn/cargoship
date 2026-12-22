//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readOnlyBaselineDir makes f's baseline directory read-only for the rest of
// the test, as for an agent whose container user doesn't own the volume.
func (f *fleetPull) readOnlyBaselineDir(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a read-only directory mode doesn't stop file creation on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	require.NoError(t, os.MkdirAll(f.baselineDir, 0o700))
	require.NoError(t, os.Chmod(f.baselineDir, 0o500))       // #nosec G302 -- the test needs a directory it can't write
	t.Cleanup(func() { _ = os.Chmod(f.baselineDir, 0o700) }) // #nosec G302 -- restores the test's own directory
}

// TestGhostshipRun_UnsavableBaselineRefusesTheConfig is #1419's repro. With a
// baseline directory the agent can't write, v5 and then v2 were both adopted,
// each run exiting 0 with an empty config_error: with no baseline saved,
// every start was a first start, so the rollback to v2 went unchecked. The
// only sign was a warning that said a restart would check against "an older"
// config. A config whose baseline can't be saved is now refused, and with
// nothing saved to fall back to the run fails and backs nothing up.
func TestGhostshipRun_UnsavableBaselineRefusesTheConfig(t *testing.T) {
	f := newFleetPull(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1419 a\n"})
	f.readOnlyBaselineDir(t)

	for _, version := range []int{5, 2} {
		f.publish(t, "w1", "w1", f.config("w1", version, "", src))
		out, err := f.runOnce(t, "w1")
		require.Error(t, err, "version %d must not be adopted without a saved baseline:\n%s", version, out)
		assert.Contains(t, err.Error(), "could not save")
		assert.Contains(t, err.Error(), "every start is a first start")
		assert.Contains(t, err.Error(), f.baselineDir, "the error must name the directory to fix")
		assert.NotContains(t, out, "a restart will check the next config against an older one")
		assert.Empty(t, f.e.manifestsUnder(t, "writers/w1"), "nothing may be backed up under version %d", version)
	}
}

// TestGhostshipRun_UnsavableBaselineKeepsTheSavedConfig: a writer with a saved
// baseline whose directory then becomes read-only keeps running the saved
// config and reports the refused one in config_error, and --once exits
// non-zero, as for any refused config (#1419). Once the directory is writable
// again the pulled config is adopted.
func TestGhostshipRun_UnsavableBaselineKeepsTheSavedConfig(t *testing.T) {
	f := newFleetPull(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1419 a\n"})

	f.publish(t, "w1", "w1", f.config("w1", 1, "", src))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)
	saved := f.savedBaseline(t, "w1")

	f.readOnlyBaselineDir(t)
	f.publish(t, "w1", "w1", f.config("w1", 2, "", src))
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, "version 2 must not be adopted when its baseline can't be saved:\n%s", out)
	st := f.status(t, "w1")
	assert.Equal(t, 1, st.ConfigVersion, "the writer must keep running the config it saved")
	assert.Contains(t, st.ConfigError, "refusing config version 2")
	assert.Contains(t, st.ConfigError, "could not save")
	assert.Contains(t, st.ConfigError, "the last one saved is version 1")
	assert.Equal(t, string(saved), string(f.savedBaseline(t, "w1")))

	require.NoError(t, os.Chmod(f.baselineDir, 0o700)) // #nosec G302 -- the test's own directory
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	st = f.status(t, "w1")
	assert.Equal(t, 2, st.ConfigVersion)
	assert.Empty(t, st.ConfigError)
}

// TestGhostshipRun_UnsavablePinRefusesTheCycle: a followed watch path whose
// pin can't be saved in the baseline is not backed up (#1419). It used to be
// backed up with a warning, so after a restart the link was pinned afresh,
// wherever it then pointed (#1359). #2740: a followed directory is pinned to
// itself on the first cycle that backs it up, so the config is adopted and
// saved while the path is missing, and the path is pinned after: as a
// directory, and then as a link. #2758 review round 2, finding 3: a
// directory's first pin that can't be saved is warned of, and the directory
// backed up unpinned, as v0.54.0 did; only a link's pin refuses the cycle.
func TestGhostshipRun_UnsavablePinRefusesTheCycle(t *testing.T) {
	f := newFleetPull(t)
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	latest := filepath.Join(base, "latest")

	// Adopted and saved while latest is missing: nothing to pin.
	f.publish(t, "w1", "w1", f.linkConfig("w1", 1, "", latest, true))
	out, _ := f.runOnce(t, "w1")
	require.Equal(t, 1, f.status(t, "w1").ConfigVersion, out)
	assert.Empty(t, f.dirPinsOf(t, "w1"), out)
	assert.Empty(t, f.rootLinksOf(t, "w1"), out)
	f.readOnlyBaselineDir(t)

	// latest is a directory, and the baseline can't take its pin to itself:
	// warned of, and backed up unpinned.
	require.NoError(t, os.Mkdir(latest, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(latest, "a.txt"), []byte("cargoship-test 1419 a\n"), 0o600))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, "a directory whose first pin can't be saved is backed up, as before v0.55.0:\n%s", out)
	line := logLine(out, "could not save a directory watch path's pin to itself, so it is not pinned")
	require.NotEmpty(t, line, "and warned of:\n%s", out)
	assert.Contains(t, line, "level=WARN")
	assert.True(t, hasAttr(line, "source", latest), line)
	assert.True(t, hasAttr(line, "baseline", f.baselineFile(t, "w1")), line)
	assert.Contains(t, line, "permission denied", "the error")
	assert.Contains(t, line, "a link made there later is pinned as a first pin, wherever it points")
	assert.Empty(t, logLine(out, dirSelfPin), out)
	st := f.status(t, "w1")
	require.Len(t, st.Sources, 1)
	assert.True(t, st.Sources[0].OK, out)
	// #2758 review round 3, finding 2: and in the heartbeat, which a fleet
	// monitor reads.
	assert.Contains(t, st.Sources[0].Warning, "the directory "+latest+" isn't pinned to itself, since its pin couldn't be "+
		"saved in this writer's baseline, "+f.baselineFile(t, "w1"))
	assert.Contains(t, st.Sources[0].Warning, "a link made there later would be pinned as a first pin")
	assert.Equal(t, []string{filepath.ToSlash(latest)}, sourcePathsUnder(f.e.manifestsUnder(t, "writers/w1")))
	assert.Empty(t, f.dirPinsOf(t, "w1"))

	// latest becomes a link, and the baseline can't take that pin either.
	run2 := filepath.Join(base, "run-2")
	require.NoError(t, os.Mkdir(run2, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(run2, "b.txt"), []byte("cargoship-test 1419 b\n"), 0o600))
	require.NoError(t, os.RemoveAll(latest))
	require.NoError(t, os.Symlink(run2, latest))
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, "a cycle whose pin can't be saved must be refused:\n%s", out)
	assert.Contains(t, err.Error(), "could not save the pin of watch path "+latest+" to "+run2)
	assert.Contains(t, err.Error(), "after a restart the link would be pinned afresh, wherever it then points")
	st = f.status(t, "w1")
	require.Len(t, st.Sources, 1)
	assert.False(t, st.Sources[0].OK)
	assert.Equal(t, []string{filepath.ToSlash(latest)}, sourcePathsUnder(f.e.manifestsUnder(t, "writers/w1")),
		"run-2 must not be backed up without a saved pin")
}

// TestGhostshipRun_StartupWideningIsLogged pins #1425: a config that widens
// scope with allow_scope_expansion was logged as such only when a refresh
// adopted it. Under --once (cron) every adoption happens at startup, so no
// widening was ever logged.
func TestGhostshipRun_StartupWideningIsLogged(t *testing.T) {
	f := newFleetPull(t)
	src1 := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1425 a\n"})
	src2 := writeSourceTree(t, map[string]string{"b.txt": "cargoship-test 1425 b\n"})

	f.publish(t, "w1", "w1", f.config("w1", 1, "", src1))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "widens scope", "a first start widens nothing")

	f.publish(t, "w1", "w1", f.config("w1", 2, "allow_scope_expansion: true\n", src1, src2))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	assert.Contains(t, out, `msg="adopted config that widens scope (allow_scope_expansion=true)" component=ghostship writer_id=w1 version=2`)
	assert.Contains(t, out, `new watch path \"`+src2+`\"`)
}
