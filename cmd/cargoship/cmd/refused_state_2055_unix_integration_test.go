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
// heartbeat carries, says so. #2060 review round 1: a cycle whose check
// couldn't run leaves one a resume completes with a snapshot too, as nothing
// showed the version changed, and its failure says that instead.
func TestRunOneSync_ARefusedCycleWhoseStateCantBeMarkedSaysSo(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes a file in a directory it can't write")
	}
	for _, tc := range []struct {
		name      string
		checks    bool
		completes func(parent string) string
	}{
		{"its check found the parent compacted", true, func(parent string) string {
			return "with no snapshot of upload " + parent + ", it would complete the upload on that version as it is now"
		}},
		{"its check couldn't run", false, func(parent string) string {
			return "nothing showed that upload " + parent + " changed, so it would complete the upload"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, parent, id := interruptedFleetCycle(t, e)
			changed := unchecked(t, parent)
			if tc.checks {
				changed = compacted(t, e, p.prefix, parent)
			}
			dir, err := resume.GetStateDir()
			require.NoError(t, err)
			lockStateDir1965(t, dir, filepath.Join(dir, id+resume.StateTempExtension))

			err = refuseCycle(t, p, id, changed)
			assert.Contains(t, err.Error(), " billed, and the budget counts ")
			assert.Contains(t, err.Error(), ". Upload "+id+"'s local resume state couldn't be marked refused (")
			assert.Contains(t, err.Error(), "), so `cargoship resume "+id+"` isn't refused before it writes anything: "+
				tc.completes(parent)+", and the budget would count what it stored twice")
		})
	}
}
