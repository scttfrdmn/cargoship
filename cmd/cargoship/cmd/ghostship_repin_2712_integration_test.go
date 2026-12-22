//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// heartbeatSource is the first source entry of writerID's heartbeat, read
// as the JSON a reader of it sees.
func (f *fleetPull) heartbeatSource(t *testing.T, writerID string) map[string]any {
	t.Helper()
	obj, err := f.e.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(f.e.bucket),
		Key: aws.String(fleet.StatusKey("writers/" + writerID))})
	require.NoError(t, err)
	defer func() { _ = obj.Body.Close() }()
	data, err := io.ReadAll(obj.Body)
	require.NoError(t, err)
	var st struct {
		Sources []map[string]any `json:"sources"`
	}
	require.NoError(t, json.Unmarshal(data, &st))
	require.Len(t, st.Sources, 1)
	return st.Sources[0]
}

// repinFromOf is the dropped pins saved in writerID's baseline (#2712).
func (f *fleetPull) repinFromOf(t *testing.T, writerID string) map[string]string {
	t.Helper()
	var b struct {
		RepinFrom map[string]string `json:"repin_from"`
	}
	require.NoError(t, json.Unmarshal(f.savedBaseline(t, writerID), &b))
	return b.RepinFrom
}

// dirPinsOf is the pins of directories saved in writerID's baseline, each
// to itself (#2731 review round 3).
func (f *fleetPull) dirPinsOf(t *testing.T, writerID string) map[string]string {
	t.Helper()
	var b struct {
		DirPins map[string]string `json:"dir_pins"`
	}
	require.NoError(t, json.Unmarshal(f.savedBaseline(t, writerID), &b))
	return b.DirPins
}

// repinsOf is the moves saved in writerID's baseline (#2712), by watch path.
func (f *fleetPull) repinsOf(t *testing.T, writerID string) map[string]fleet.Repin {
	t.Helper()
	var b struct {
		Repins map[string]fleet.Repin `json:"repins"`
	}
	require.NoError(t, json.Unmarshal(f.savedBaseline(t, writerID), &b))
	return b.Repins
}

// monitorWarns runs fleet monitor --once over the fleet at the bucket root,
// where the agent's writers keep their data, and returns its warned-writer
// line, or "" when it passed.
func (f *fleetPull) monitorWarns(t *testing.T) string {
	t.Helper()
	out, err := f.e.monitorOnce(t, "s3://"+f.e.bucket, "--threshold", "1h")
	line := logLine(out, "writer warned: its last cycle worked around a problem without failing")
	if line == "" {
		require.NoError(t, err, out)
		return ""
	}
	require.Error(t, err, "fleet monitor --once passed a warned writer:\n%s", out)
	return line
}

// hasAttr reports whether line, slog's text, has the attribute key=value,
// with value quoted or not, as the handler writes it.
func hasAttr(line, key, value string) bool {
	return strings.Contains(line, " "+key+"="+value) || strings.Contains(line, " "+key+"="+strconv.Quote(value))
}

// logLine is the line of out that logs msg, or "".
func logLine(out, msg string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, `msg="`+msg+`"`) {
			return l
		}
	}
	return ""
}

const (
	repinElsewhere = "re-pinned a symbolic-link watch path to another directory"
	repinSame      = "re-pinned a symbolic-link watch path to the directory it was pinned to before"
	firstPin       = "pinned a symbolic-link watch path to its directory"
	nowADirectory  = "a symbolic-link watch path is now a directory, not a link"
)

// TestGhostshipRun_ARepinToAnotherDirectoryIsWarnedAndRecorded pins #2712.
// A changed config with allow_scope_expansion drops every pin, whatever it
// widens, so a link repointed on the box (to another share, say) was
// followed at the next such config, logged at info as a first pin, and the
// heartbeat said nothing. Now the cycle that pins it to another directory
// logs it at warn, naming both, and its heartbeat source entry records both
// (repinned_from, repinned_to), when (repinned_at), and warns. The review:
// so does every heartbeat after it, until the writer adopts a later config
// version, so a fleet monitor that samples a later one still alerts. A
// re-pin to the same directory stays at info, and records nothing.
func TestGhostshipRun_ARepinToAnotherDirectoryIsWarnedAndRecorded(t *testing.T) {
	f := newFleetPull(t)
	latest, run42, run43 := linkedRuns(t)

	f.publish(t, "w1", "w1", f.linkConfig("w1", 1, "", latest, true))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)
	assert.NotEmpty(t, logLine(out, firstPin), out)
	assert.Empty(t, logLine(out, repinElsewhere), out)

	// The link is repointed on the box, and a changed config with
	// allow_scope_expansion is published, for whatever reason.
	retarget(t, latest, run43)
	f.publish(t, "w1", "w1", f.linkConfig("w1", 2, "allow_scope_expansion: true\n", latest, true))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	line := logLine(out, repinElsewhere)
	require.NotEmpty(t, line, "the re-pin elsewhere is logged as one:\n%s", out)
	assert.Contains(t, line, "level=WARN")
	assert.True(t, hasAttr(line, "directory", run43), line)
	assert.True(t, hasAttr(line, "previous_directory", run42), line)
	assert.Empty(t, logLine(out, firstPin), "and not as a first pin")
	assert.Equal(t, map[string]string{latest: run43}, f.rootLinksOf(t, "w1"))
	assert.Empty(t, f.repinFromOf(t, "w1"), "the dropped pin is consumed with the new one's save")
	src := f.heartbeatSource(t, "w1")
	assert.Equal(t, run42, src["repinned_from"])
	assert.Equal(t, run43, src["repinned_to"])
	assert.Equal(t, true, src["ok"])
	warning, _ := src["warning"].(string)
	assert.Contains(t, warning, "now pinned to "+run43+", not "+run42)
	assert.Contains(t, warning, "allow_scope_expansion")
	assert.NotEmpty(t, src["repinned_at"])
	assert.Equal(t, run43, f.repinsOf(t, "w1")[latest].To)

	// The next cycle, a restart under the same config, re-pins nothing, and
	// its heartbeat still reports the move, as found, so a fleet monitor that
	// samples it alerts (#2712 review).
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	assert.Empty(t, logLine(out, repinElsewhere), out)
	later := f.heartbeatSource(t, "w1")
	assert.Equal(t, run42, later["repinned_from"])
	assert.Equal(t, run43, later["repinned_to"])
	assert.Equal(t, src["repinned_at"], later["repinned_at"], "dated when the writer found it")
	assert.Equal(t, warning, later["warning"])
	line = f.monitorWarns(t)
	require.NotEmpty(t, line, "fleet monitor sampled a later heartbeat and didn't warn")
	assert.Contains(t, line, "now pinned to "+run43+", not "+run42)

	// A later config version acknowledges it.
	f.publish(t, "w1", "w1", f.linkConfig("w1", 3, "", latest, true))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	src = f.heartbeatSource(t, "w1")
	assert.NotContains(t, src, "repinned_from")
	assert.NotContains(t, src, "repinned_to")
	assert.NotContains(t, src, "repinned_at")
	assert.NotContains(t, src, "warning")
	assert.Empty(t, f.repinsOf(t, "w1"))
	assert.Empty(t, f.monitorWarns(t))

	// A re-pin to the directory it was pinned to stays at info.
	f.publish(t, "w1", "w1", f.linkConfig("w1", 4, "allow_scope_expansion: true\n", latest, true))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	line = logLine(out, repinSame)
	require.NotEmpty(t, line, out)
	assert.Contains(t, line, "level=INFO")
	assert.Empty(t, logLine(out, repinElsewhere), out)
	src = f.heartbeatSource(t, "w1")
	assert.NotContains(t, src, "repinned_from")
	assert.NotContains(t, src, "warning")
	assert.Equal(t, map[string]string{latest: run43}, f.rootLinksOf(t, "w1"))
}

// TestGhostshipRun_ADroppedPinIsComparedAfterARestart: the dropped pin is
// saved in the baseline until the path is pinned again (#2712). A cycle that
// can't pin the link, here because it doesn't resolve, leaves it there, and
// the next start compares its pin with it.
func TestGhostshipRun_ADroppedPinIsComparedAfterARestart(t *testing.T) {
	f := newFleetPull(t)
	latest, run42, run43 := linkedRuns(t)

	f.publish(t, "w1", "w1", f.linkConfig("w1", 1, "", latest, true))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)

	retarget(t, latest, filepath.Join(filepath.Dir(run42), "missing"))
	f.publish(t, "w1", "w1", f.linkConfig("w1", 2, "allow_scope_expansion: true\n", latest, true))
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "doesn't resolve to a directory")
	assert.Empty(t, f.rootLinksOf(t, "w1"), "the widening config dropped the pin")
	assert.Equal(t, map[string]string{latest: run42}, f.repinFromOf(t, "w1"), "and the baseline keeps what it was")

	retarget(t, latest, run43)
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	line := logLine(out, repinElsewhere)
	require.NotEmpty(t, line, out)
	assert.True(t, hasAttr(line, "previous_directory", run42), line)
	src := f.heartbeatSource(t, "w1")
	assert.Equal(t, run42, src["repinned_from"])
	assert.Equal(t, run43, src["repinned_to"])
	assert.Empty(t, f.repinFromOf(t, "w1"))
}

// TestGhostshipRun_ALinkThatBecameADirectoryIsWarnedAndResolved pins the
// #2712 review. A followed link that is a directory once a widening config
// dropped its pin was backed up as one silently, and the dropped pin stayed in
// the baseline. Months on, when the path was a link again, its pin was
// compared with that stale one and reported a move that had long been
// resolved. Now the cycle that finds the directory warns, naming the
// directory the link was pinned to, every heartbeat reports it until a later
// config version, and the dropped pin is resolved. #2731 review round 2: and
// the directory is pinned to itself. Resolved and unpinned, a link made
// there later, even to /etc, was pinned as a first pin at info and backed up
// under a config without allow_scope_expansion. It is refused now, as any
// pinned path's move is, until a config with it lets the writer follow it.
func TestGhostshipRun_ALinkThatBecameADirectoryIsWarnedAndResolved(t *testing.T) {
	f := newFleetPull(t)
	latest, run42, run43 := linkedRuns(t)

	f.publish(t, "w1", "w1", f.linkConfig("w1", 1, "", latest, true))
	out, err := f.runOnce(t, "w1")
	require.NoError(t, err, out)

	// The link is replaced by a directory, and a widening config follows.
	require.NoError(t, os.Remove(latest))
	require.NoError(t, os.Mkdir(latest, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(latest, "local.txt"), []byte("cargoship-test 2712 local\n"), 0o600))
	f.publish(t, "w1", "w1", f.linkConfig("w1", 2, "allow_scope_expansion: true\n", latest, true))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	line := logLine(out, nowADirectory)
	assert.NotEmpty(t, line, "the directory is named as a move:\n%s", out) // and the test goes on to the next pin
	assert.Contains(t, line, "level=WARN")
	assert.True(t, hasAttr(line, "previous_directory", run42), line)
	assert.Empty(t, f.repinFromOf(t, "w1"), "the dropped pin is resolved")
	assert.Equal(t, map[string]string{latest: latest}, f.dirPinsOf(t, "w1"), "the directory is pinned to itself")
	// #2731 review round 3: in dir_pins, not root_links. An agent rolled
	// back to v0.54.0 reads root_links alone, and refuses on every cycle a
	// path pinned there that is no longer reached through a link, until a
	// config with allow_scope_expansion.
	assert.NotContains(t, f.rootLinksOf(t, "w1"), latest, "a v0.54.0 agent refuses a directory root_links pins")
	src := f.heartbeatSource(t, "w1")
	assert.Equal(t, run42, src["repinned_from"])
	assert.Equal(t, latest, src["repinned_to"])
	warning, _ := src["warning"].(string)
	assert.Contains(t, warning, "now a directory, not a symbolic link to "+run42)
	assert.Contains(t, warning, "allow_scope_expansion: true, since the writer pinned the directory to itself",
		"a link made again is a move, so the advice says it takes a widening config")

	// A later sample still warns, until a later config version.
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	assert.Empty(t, logLine(out, nowADirectory), "found once")
	assert.Contains(t, f.monitorWarns(t), "now a directory")
	f.publish(t, "w1", "w1", f.linkConfig("w1", 3, "", latest, true))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	assert.NotContains(t, f.heartbeatSource(t, "w1"), "repinned_from")
	assert.Empty(t, f.monitorWarns(t))

	// The directory, pinned to itself, is backed up as before.
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)

	// Months on the path is a link again, under a config without
	// allow_scope_expansion: a move from the directory it is pinned to, so
	// it is refused, not pinned as a first pin.
	require.NoError(t, os.RemoveAll(latest))
	require.NoError(t, os.Symlink(run43, latest))
	out, err = f.runOnce(t, "w1")
	require.Error(t, err, "a link made where the pinned directory was is followed:\n%s", out)
	assert.Contains(t, err.Error(), "#1359")
	assert.Contains(t, err.Error(), run43)
	assert.Empty(t, logLine(out, firstPin), out)
	assert.Equal(t, map[string]string{latest: latest}, f.dirPinsOf(t, "w1"), "the pin is kept")
	assert.Empty(t, f.rootLinksOf(t, "w1"))

	// A config with allow_scope_expansion lets the writer follow it, a move
	// from the directory, warned of and reported, not a stale one's.
	f.publish(t, "w1", "w1", f.linkConfig("w1", 4, "allow_scope_expansion: true\n", latest, true))
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	line = logLine(out, repinElsewhere)
	require.NotEmpty(t, line, out)
	assert.True(t, hasAttr(line, "previous_directory", latest), "the move is from the directory, not run-42:\n%s", line)
	src = f.heartbeatSource(t, "w1")
	assert.Equal(t, latest, src["repinned_from"])
	assert.Equal(t, run43, src["repinned_to"])
	assert.Equal(t, map[string]string{latest: run43}, f.rootLinksOf(t, "w1"))
	assert.Empty(t, f.dirPinsOf(t, "w1"), "the link's pin replaces the directory's")
}
