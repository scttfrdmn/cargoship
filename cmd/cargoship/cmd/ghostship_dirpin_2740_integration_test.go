//go:build integration

package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// dirSelfPin is the log message of a followed watch path that is a
// directory, pinned to itself on its first cycle (#2740).
const dirSelfPin = "pinned a directory watch path to itself"

// TestGhostshipRun_ANeverLinkedDirectoryIsPinnedToItself pins #2740. #2731
// pinned a followed path that turned from a link into a directory to itself,
// but one that always was a plain directory had no pin. A symbolic link made
// there later, to anywhere (/etc, say), was pinned by the next cycle as a
// first pin, logged at INFO, and its target backed up under a config without
// allow_scope_expansion. Now the first cycle that backs such a directory up
// pins it to itself, in the baseline's dir_pins, so that link is a move: it
// is refused until a config with allow_scope_expansion, and then warned of.
func TestGhostshipRun_ANeverLinkedDirectoryIsPinnedToItself(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	f := newFleetPull(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	data, elsewhere := filepath.Join(base, "data"), filepath.Join(base, "elsewhere")
	for dir, body := range map[string]string{data: "cargoship-test 2740 data\n", elsewhere: "cargoship-test 2740 elsewhere\n"} {
		require.NoError(t, os.Mkdir(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.Base(dir)+".txt"), []byte(body), 0o600))
	}

	f.publish(t, "w1", "w1", f.linkConfig("w1", 1, "", data, true))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)
	line := logLine(out, dirSelfPin)
	require.NotEmpty(t, line, "the first cycle pins the directory to itself:\n%s", out)
	assert.Contains(t, line, "level=INFO")
	assert.True(t, hasAttr(line, "directory", data), line)
	assert.Empty(t, logLine(out, firstPin), out)
	assert.Equal(t, map[string]string{data: data}, f.dirPinsOf(t, "w1"))
	// As for #2731's pin: in dir_pins, not root_links, which an agent rolled
	// back to v0.54.0 reads, and refuses a path pinned there that no link
	// reaches.
	assert.Empty(t, f.rootLinksOf(t, "w1"))
	src := f.heartbeatSource(t, "w1")
	assert.NotContains(t, src, "warning", "a first pin is no move")

	// Pinned once: the next cycle pins nothing, and saves no baseline.
	before := f.savedBaseline(t, "w1")
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	assert.Empty(t, logLine(out, dirSelfPin), out)
	assert.Equal(t, string(before), string(f.savedBaseline(t, "w1")))

	// The directory is replaced by a link elsewhere, under a config without
	// allow_scope_expansion: a move from the directory, refused.
	require.NoError(t, os.RemoveAll(data))
	require.NoError(t, os.Symlink(elsewhere, data))
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, "a link made where a never-linked directory was is followed:\n%s", out)
	assert.Contains(t, err.Error(), "watch path "+data+" is a symbolic link to "+elsewhere+
		", but this writer pinned it to "+data+" when it first backed it up (#1359)")
	assert.Empty(t, logLine(out, firstPin), out)
	assert.Equal(t, string(before), string(f.savedBaseline(t, "w1")), "a refused cycle leaves the baseline as it was")
	assert.Equal(t, []string{filepath.ToSlash(data)}, sourcePathsUnder(f.e.manifestsUnder(t, "writers/w1")),
		"the link's target must not be backed up")

	// A config version without allow_scope_expansion keeps the pin.
	f.publish(t, "w1", "w1", f.linkConfig("w1", 2, "", data, true))
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "pinned it to "+data)
	assert.Equal(t, map[string]string{data: data}, f.dirPinsOf(t, "w1"))

	// One with it lets the writer follow the link: a move from the
	// directory, warned of and reported, not a first pin.
	f.publish(t, "w1", "w1", f.linkConfig("w1", 3, "allow_scope_expansion: true\n", data, true))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	line = logLine(out, repinElsewhere)
	require.NotEmpty(t, line, "the link is pinned as a move:\n%s", out)
	assert.Contains(t, line, "level=WARN")
	assert.True(t, hasAttr(line, "directory", elsewhere), line)
	assert.True(t, hasAttr(line, "previous_directory", data), line)
	assert.Empty(t, logLine(out, firstPin), "and not as a first pin")
	src = f.heartbeatSource(t, "w1")
	assert.Equal(t, data, src["repinned_from"])
	assert.Equal(t, elsewhere, src["repinned_to"])
	assert.NotEmpty(t, src["warning"])
	assert.Equal(t, map[string]string{data: elsewhere}, f.rootLinksOf(t, "w1"))
	assert.Empty(t, f.dirPinsOf(t, "w1"), "the link's pin replaces the directory's")
	assert.NotEmpty(t, f.monitorWarns(t))
}

// TestGhostshipRun_ADirectoryNotFollowedIsNotPinned: only a watch path that
// sets follow_root_symlink is pinned to itself (#2740). One that doesn't
// refuses any link made there, pinned or not. #2758 review: the directory is
// t.TempDir() with its links resolved, as the test above takes it: on macOS
// it is under /var, a link to /private/var, which a path that doesn't set
// follow_root_symlink is refused through (#1417) wherever testenv leaves
// TMPDIR unresolved.
func TestGhostshipRun_ADirectoryNotFollowedIsNotPinned(t *testing.T) {
	f := newFleetPull(t)
	data, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(data, "data.txt"), []byte("cargoship-test 2740 unfollowed\n"), 0o600))

	f.publish(t, "w1", "w1", f.linkConfig("w1", 1, "", data, false))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)
	assert.Empty(t, logLine(out, dirSelfPin), out)
	assert.Empty(t, f.dirPinsOf(t, "w1"))
}

// TestGhostshipRun_ALinkSwappedInIsNotSelfPinned pins #2758 review: the
// first cycle found the followed watch path a directory reached through no
// link, then resolved it again to pin it to itself. A link to /etc, say,
// swapped in between the two was followed, and its target pinned, so the
// next cycle backed /etc up as the pinned directory, with no
// allow_scope_expansion and no warning. The pin is the path itself, made
// absolute, resolved no more: the link swapped in is a move on the next
// cycle, refused.
func TestGhostshipRun_ALinkSwappedInIsNotSelfPinned(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	f := newFleetPull(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	data, elsewhere := filepath.Join(base, "data"), filepath.Join(base, "elsewhere")
	for dir, body := range map[string]string{data: "cargoship-test 2758 data\n", elsewhere: "cargoship-test 2758 elsewhere\n"} {
		require.NoError(t, os.Mkdir(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.Base(dir)+".txt"), []byte(body), 0o600))
	}
	var swapped []string
	var swapErr error
	selfPinning = func(path string) {
		swapped = append(swapped, path)
		if len(swapped) > 1 {
			return
		}
		if swapErr = os.RemoveAll(data); swapErr == nil {
			swapErr = os.Symlink(elsewhere, data)
		}
	}
	t.Cleanup(func() { selfPinning = nil })

	f.publish(t, "w1", "w1", f.linkConfig("w1", 1, "", data, true))
	out, _ := f.runOnce(t, "w1")
	require.NoError(t, swapErr)
	require.Equal(t, []string{data}, swapped, "the hook runs once, before the pin:\n%s", out)
	assert.NotEqual(t, map[string]string{data: elsewhere}, f.dirPinsOf(t, "w1"),
		"the pin must not point through the link swapped in:\n%s", out)
	assert.Equal(t, map[string]string{data: data}, f.dirPinsOf(t, "w1"), out)
	assert.Empty(t, f.rootLinksOf(t, "w1"))
	assert.False(t, hasAttr(logLine(out, dirSelfPin), "directory", elsewhere), out)

	// The next cycle reads the link swapped in as a move from the directory
	// pinned, refused under a config without allow_scope_expansion.
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, "the link swapped in is followed:\n%s", out)
	assert.Contains(t, err.Error(), "watch path "+data+" is a symbolic link to "+elsewhere+
		", but this writer pinned it to "+data+" when it first backed it up (#1359)")
	assert.Empty(t, logLine(out, firstPin), out)
	for _, src := range sourcePathsUnder(f.e.manifestsUnder(t, "writers/w1")) {
		assert.NotEqual(t, filepath.ToSlash(elsewhere), src, "the link's target must not be backed up as the pinned directory")
	}
}

// TestGhostshipRun_ADirectoryThatDoesntResolveIsBackedUp pins #2758 review,
// finding 3: a followed directory that can't be resolved (some Windows
// shares and reparse points) was refused on every cycle, by its pin to
// itself, which resolved it, where v0.54.0 backed it up. The pin is the
// path, made absolute, and a later cycle matches it as that: no cycle
// resolves the path, so each one backs it up.
func TestGhostshipRun_ADirectoryThatDoesntResolveIsBackedUp(t *testing.T) {
	f := newFleetPull(t)
	data, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(data, "data.txt"), []byte("cargoship-test 2758 unresolved\n"), 0o600))
	was := resolvePinned
	resolvePinned = func(string) (string, error) { return "", errors.New("cargoship-test 2758: doesn't resolve") }
	t.Cleanup(func() { resolvePinned = was })

	f.publish(t, "w1", "w1", f.linkConfig("w1", 1, "", data, true))
	for cycle := 1; cycle <= 2; cycle++ {
		require.NoError(t, os.WriteFile(filepath.Join(data, "data.txt"),
			[]byte("cargoship-test 2758 unresolved, cycle "+strconv.Itoa(cycle)+"\n"), 0o600))
		out, err := f.runOnce(t, "w1")
		require.NoError(t, err, "cycle %d backs the directory up:\n%s", cycle, out)
		assert.NotEmpty(t, logLine(out, "backup cycle complete"), "cycle %d: %s", cycle, out)
		assert.Equal(t, map[string]string{data: data}, f.dirPinsOf(t, "w1"), "cycle %d: %s", cycle, out)
	}
}

// relativeNotPinned is the log message of a followed watch path that is a
// relative directory, which isn't pinned to itself (#2758 review round 2).
const relativeNotPinned = "a relative directory watch path is not pinned to itself"

// TestGhostshipRun_ARelativeDirectoryIsNotSelfPinned pins #2758 review round
// 2, finding 1: a followed watch path written relative (path: data) was
// pinned to itself made absolute, which depends on the working directory.
// After a restart from another, neither matched, and every cycle was
// refused, where v0.54.0 backed the path up. A relative path isn't pinned to
// itself: it is backed up as before, with a warning to make it absolute.
func TestGhostshipRun_ARelativeDirectoryIsNotSelfPinned(t *testing.T) {
	f := newFleetPull(t)
	var cwds [2]string
	for i := range cwds {
		base, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		cwds[i] = base
		require.NoError(t, os.Mkdir(filepath.Join(base, "data"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(base, "data", "data.txt"),
			[]byte("cargoship-test 2758 relative "+strconv.Itoa(i)+"\n"), 0o600))
	}

	// sign-config refuses a relative watch path since #1614, but an agent
	// runs one a config signed before that holds.
	f.publishSignedBeforeStrictKeys(t, "w1", f.linkConfig("w1", 1, "", "data", true))
	for i, cwd := range cwds {
		t.Chdir(cwd) // a restart from another working directory
		out, err := f.runOnce(t, "w1")
		require.NoError(t, err, "cycle %d, from %s:\n%s", i+1, cwd, out)
		line := logLine(out, relativeNotPinned)
		require.NotEmpty(t, line, "cycle %d warns that the path isn't pinned:\n%s", i+1, out)
		assert.Contains(t, line, "level=WARN")
		assert.True(t, hasAttr(line, "source", "data"), line)
		assert.Empty(t, logLine(out, dirSelfPin), out)
		assert.Empty(t, f.dirPinsOf(t, "w1"), out)
		assert.NotEmpty(t, logLine(out, "backup cycle complete"), out)
	}
}

// TestGhostshipRun_AFollowedFileIsLeftToTheScan pins #2758 review round 2,
// finding 2: a followed watch path that is a regular file (or a FIFO, or a
// socket) was refused on every cycle as "not a directory now", which it
// never was, where the old check only skipped the pin. It isn't pinned, and
// is left to the cycle's own checks (#705, #2206), as in v0.54.0: refused as
// one that doesn't set follow_root_symlink is.
func TestGhostshipRun_AFollowedFileIsLeftToTheScan(t *testing.T) {
	f := newFleetPull(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	file := filepath.Join(base, "data.txt")
	require.NoError(t, os.WriteFile(file, []byte("cargoship-test 2758 a file\n"), 0o600))

	f.publish(t, "w1", "w1", f.linkConfig("w1", 1, "", file, true))
	out, err := f.runOnce(t, "w1")
	require.Error(t, err, "a file isn't backed up:\n%s", out)
	assert.NotContains(t, err.Error(), "follow_root_symlink is set on", "the self-pin's refusal")
	assert.Empty(t, logLine(out, dirSelfPin), out)
	assert.Empty(t, f.dirPinsOf(t, "w1"))

	// The cycle's own refusal, as for a path that doesn't set
	// follow_root_symlink, which is never pinned.
	f.publish(t, "w2", "w2", f.linkConfig("w2", 1, "", file, false))
	_, unfollowed := f.runOnce(t, "w2")
	require.Error(t, unfollowed)
	assert.Equal(t, unfollowed.Error(), err.Error())
}

// TestGhostshipRun_ASupersededBaselineRefusesTheSelfPin pins #2758 review
// round 3, finding 1: a first pin of a directory to itself that couldn't be
// saved was warned of and the directory backed up, even when the save was
// refused because another process for the writer had saved a newer
// baseline, which this one hasn't checked against: the cycle ran under a
// config that may be stale. That save refuses the cycle, as a link's does
// (#1419, #2408), and the next cycle reloads the baseline first.
func TestGhostshipRun_ASupersededBaselineRefusesTheSelfPin(t *testing.T) {
	f := newFleetPull(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	data := filepath.Join(base, "data")

	// Adopted and saved while data is missing: nothing to pin.
	f.publish(t, "w1", "w1", f.linkConfig("w1", 1, "", data, true))
	out, _ := f.runOnce(t, "w1")
	require.Equal(t, 1, f.status(t, "w1").ConfigVersion, out)
	require.NoError(t, os.Mkdir(data, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(data, "data.txt"), []byte("cargoship-test 2758 superseded\n"), 0o600))

	// Another process for w1 saves version 2 while this cycle pins data.
	privPEM, err := os.ReadFile(f.priv)
	require.NoError(t, err)
	priv, err := fleet.LoadConfigPrivateKey(privPEM)
	require.NoError(t, err)
	pubPEM, err := os.ReadFile(f.pub)
	require.NoError(t, err)
	pub, err := fleet.LoadConfigPublicKey(pubPEM)
	require.NoError(t, err)
	store, err := fleet.NewBaselineStore(f.baselineDir)
	require.NoError(t, err)
	control := fleet.ControlLocation(f.e.bucket, fleet.ControlPrefix(f.base, "w1"))
	raw := []byte(floored(f.linkConfig("w1", 2, "", data, true)))
	var saveErr error
	selfPinning = func(string) {
		saveErr = store.Save(fleet.Baseline{Control: control, WriterID: "w1", Version: 2, Config: raw,
			Signature: fleet.SignBoundConfig(priv, raw, "w1", control)}, pub)
	}
	t.Cleanup(func() { selfPinning = nil })

	out, err = f.runOnce(t, "w1")
	require.NoError(t, saveErr)
	require.Error(t, err, "a cycle whose baseline another process took must be refused:\n%s", out)
	assert.Contains(t, err.Error(), "could not save the pin of watch path "+data+" to "+data)
	assert.Contains(t, err.Error(), "The next cycle reloads the saved baseline first")
	assert.Empty(t, logLine(out, "could not save a directory watch path's pin to itself"), "not warned of and backed up: %s", out)
	assert.Empty(t, f.e.manifestsUnder(t, "writers/w1"), "nothing is backed up under a config that may be stale")
}
