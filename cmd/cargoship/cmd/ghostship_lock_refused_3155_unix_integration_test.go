//go:build integration && unix

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestGhostshipRun_ACycleThatCantTakeTheLockIsFailedInTheFleetsStatus pins
// #3155 review, round 9, item 3. Until round 8, a fleet agent that can't
// write its local resume state directory went on with a warning every
// cycle, and uploaded. Every cycle is refused now, before it stores
// anything. The refusal names the state directory, as resolved, and what to
// mount (round 10, item 1: a directory the agent's uid can write at the one
// that holds it, and not the cause round 9's named), and the cycle is failed
// everywhere an operator looks. The heartbeat has the source not ok, with
// the refusal as its last_error. fleet status shows the writer HEALTHY NO,
// with the refusal as its LAST ERROR. fleet monitor --once alerts on it,
// and exits 1.
func TestGhostshipRun_ACycleThatCantTakeTheLockIsFailedInTheFleetsStatus(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a mode never keeps a directory from root")
	}
	f := newFleetPull(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 3155 round 9 agent\n"), 0o600))
	f.publish(t, "w1", "w1", scanIntervalConfig(1, f.e.bucket, src, "1h"))
	state, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(state, 0o700))
	require.NoError(t, os.Chmod(state, 0o500))
	t.Cleanup(func() { _ = os.Chmod(state, 0o700) })
	refusal := []string{
		"refusing to run upload", "so nothing was stored", state,
		fmt.Sprintf("mount a directory uid %d can write at %s, which holds the state directory, %s,",
			os.Getuid(), filepath.Dir(state), state),
	}

	out, err := f.runOnce(t, "w1")
	require.Error(t, err, "a --once run whose cycle failed fails: %s", out)
	st, ok := f.readStatus("w1")
	require.True(t, ok, "the agent writes its heartbeat for the failed cycle: %s", out)
	require.Len(t, st.Sources, 1)
	ss := st.Sources[0]
	assert.False(t, ss.OK, "the heartbeat has the source failed")
	for _, want := range refusal {
		assert.Contains(t, ss.LastError, want)
	}
	assert.False(t, st.Healthy(), "the writer isn't healthy")
	for _, k := range f.e.keys(t, "") {
		assert.NotContains(t, "/"+k, "/uploads/", "the cycle stored nothing of an upload")
	}

	status, err := runOut(t, NewFleetCmd(), "status", "s3://"+f.e.bucket, "--region", testRegion)
	require.NoError(t, err, status)
	var row string
	for _, line := range strings.Split(status, "\n") {
		if strings.HasPrefix(line, "w1 ") {
			row = line
		}
	}
	require.NotEmpty(t, row, "fleet status lists the writer:\n%s", status)
	assert.Contains(t, row, " NO ", "fleet status shows it HEALTHY NO:\n%s", status)
	assert.Contains(t, row, "refusing to run upload", "with the refusal as its LAST ERROR:\n%s", status)

	monitor, err := runOut(t, NewFleetCmd(), "monitor", "s3://"+f.e.bucket, "--once", "--region", testRegion)
	require.Error(t, err, "fleet monitor --once fails on an unhealthy writer: %s", monitor)
	assert.Contains(t, monitor, "writer unhealthy")
	assert.Contains(t, monitor, "refusing to run upload")
}
