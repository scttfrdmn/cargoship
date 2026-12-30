//go:build integration && unix

package cmd

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeClean_KeepsAHeldUploadsStateAndClearsAFailedRemovalsMark is the
// #3046 review's, round 3, on a local store and an S3 store on the
// emulator: `resume clean` keeps the state of an upload whose reservation a
// run on this machine holds, saying so, and clears the mark of a state it
// couldn't remove, so its reservation says to resume it again.
func TestResumeClean_KeepsAHeldUploadsStateAndClearsAFailedRemovalsMark(t *testing.T) {
	for _, s3Store := range []bool{false, true} {
		t.Run(fmt.Sprintf("held, S3 store %v", s3Store), func(t *testing.T) {
			e := newUploadEmulator(t)
			useEitherBudgetStore(t, e, s3Store)
			runBudgetCmd(t, "set", "--global", "--cost", "1000")
			id := fmt.Sprintf("20261230-%016x", time.Now().UnixNano())
			unfinishedState(t, e, id, t.TempDir(), "clean-3046-r3", time.Now().Add(-48*time.Hour))
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			hold, err := enforceBudgetCaps(context.Background(), io.Discard, mgr, "", "STANDARD", testRegion,
				budgetLoad{sizeGB: 0.001, objects: 1})
			require.NoError(t, err)
			defer endBudgetHold(io.Discard, hold)
			nameBudgetHold(io.Discard, hold, id)
			ranBudgetHold(io.Discard, hold, storedRun, "")
			r := heldReservationOf(t, id)

			out, err := runOut(t, NewResumeCmd(), "clean")
			require.NoError(t, err, out)
			assert.True(t, resume.StateExists(id), "its run holds its reservation, which says to resume it")
			assert.Contains(t, out, "Kept the resume state of upload "+id)
			assert.Contains(t, out, r.ID)
			assert.Contains(t, out, "may still be running, or may have crashed")

			out, err = runOut(t, NewResumeCmd(), "clean", id)
			require.Error(t, err, out)
			assert.True(t, resume.StateExists(id))
			assert.False(t, heldReservationOf(t, id).StateRemoved)
		})
		t.Run(fmt.Sprintf("a removal that fails, S3 store %v", s3Store), func(t *testing.T) {
			e := newUploadEmulator(t)
			useEitherBudgetStore(t, e, s3Store)
			runBudgetCmd(t, "set", "--global", "--cost", "1000")
			id := fmt.Sprintf("20261230-%016x", time.Now().UnixNano())
			unfinishedState(t, e, id, t.TempDir(), "clean-3046-r3", time.Now().Add(-48*time.Hour))
			leaveStoppedRun(t, id)
			lockStateDir(t)

			out, err := runOut(t, NewResumeCmd(), "clean", id)
			require.Error(t, err, out)
			assert.True(t, resume.StateExists(id))
			r := heldReservationOf(t, id)
			assert.False(t, r.StateRemoved, "its state is there, so a resume can finish it")
			assert.Empty(t, r.Location, "the location the mark recorded is cleared with it")
			assert.NotContains(t, out, "no resume can finish it")
		})
	}
}
