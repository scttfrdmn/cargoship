//go:build integration && unix

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestRunOneSync_ARefusedCycleWhoseStateCantBeMarkedSaysSo pins #2055's
// failed mark. A refused cycle whose resume state can't be marked refused
// leaves one a resume without a snapshot completes, counting what the cycle
// stored a second time. Its failure, the line the agent logs and the
// heartbeat carries, says so.
func TestRunOneSync_ARefusedCycleWhoseStateCantBeMarkedSaysSo(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes a file in a directory it can't write")
	}
	e := newUploadEmulator(t)
	p, parent, id := interruptedFleetCycle(t, e)
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	lockStateDir1965(t, dir, filepath.Join(dir, id+resume.StateTempExtension))

	err = refuseCycle(t, p, parent, id)
	assert.Contains(t, err.Error(), " billed, and the budget counts ")
	assert.Contains(t, err.Error(), ". Upload "+id+"'s local resume state couldn't be marked refused (")
	assert.Contains(t, err.Error(), "), so `cargoship resume "+id+"` isn't refused before it writes anything: with no "+
		"snapshot of upload "+parent+", it would complete the upload on that version as it is now, and the budget "+
		"would count what it stored twice")
}
