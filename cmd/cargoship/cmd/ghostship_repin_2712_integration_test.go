//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"io"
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
)

// TestGhostshipRun_ARepinToAnotherDirectoryIsWarnedAndRecorded pins #2712.
// A changed config with allow_scope_expansion drops every pin, whatever it
// widens, so a link repointed on the box (to another share, say) was
// followed at the next such config, logged at info as a first pin, and the
// heartbeat said nothing. Now the cycle that pins it to another directory
// logs it at warn, naming both, and its heartbeat source entry records both
// (repinned_from, repinned_to) and warns. The next cycle's doesn't. A re-pin
// to the same directory stays at info, and records nothing.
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

	// The next cycle re-pins nothing, so its heartbeat records nothing.
	out, err = f.runOnce(t, "w1")
	require.NoError(t, err, out)
	src = f.heartbeatSource(t, "w1")
	assert.NotContains(t, src, "repinned_from")
	assert.NotContains(t, src, "repinned_to")
	assert.NotContains(t, src, "warning")

	// A re-pin to the directory it was pinned to stays at info.
	f.publish(t, "w1", "w1", f.linkConfig("w1", 3, "allow_scope_expansion: true\n", latest, true))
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
