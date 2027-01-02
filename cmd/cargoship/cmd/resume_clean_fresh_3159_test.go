package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// #3159 review, round 2: each form of `resume clean` decided what to do with
// a state from a read made before it took the lock of the upload's runs:
// the ID form from its LoadState, the others from their listing. A run
// that finished, or stored the state again, between that read and the take
// was judged on the read: the clean marked the budget reservation of an
// upload just completed as one whose unfinished state it removed, or
// removed a state on an age or a completion it no longer had. These put a
// run's write of the state just before the take (cleanLocker), and pin
// that the clean judges each state on a read made holding its lock.

// beforeTake3159 is cleanLock, with write, a run's write of upload id's
// state, made just before it takes the lock.
func beforeTake3159(write func(id string)) cleanLocker {
	return func(id string) (*resume.UploadLock, bool, error) {
		write(id)
		return cleanLock(id)
	}
}

// storedAgain3159 is a run's write of upload id's state: it stores it again
// changed by change.
func storedAgain3159(t *testing.T, change func(s *resume.UploadState)) func(id string) {
	t.Helper()
	return func(id string) {
		t.Helper()
		s, err := resume.LoadState(id)
		require.NoError(t, err)
		change(s)
		require.NoError(t, resume.SaveState(s))
	}
}

// completed3159 is the write of a run that completes the upload.
func completed3159(t *testing.T) func(id string) {
	return storedAgain3159(t, func(s *resume.UploadState) { s.CompletedFiles, s.Completed = s.TotalFiles, true })
}

// removed3159 is a run's, or another clean's, removal of the state.
func removed3159(t *testing.T) func(id string) {
	return func(id string) { require.NoError(t, resume.DeleteStateNoting(id, resume.NotesTo(io.Discard))) }
}

// cleanForm3159 is a form of `resume clean` with lock: the count it says it
// removed, its warnings and its error.
type cleanForm3159 func(id string, lock cleanLocker) (int, string, error)

// cleanByID3159 is `resume clean <id>`, which removes one state, or none.
func cleanByID3159(id string, lock cleanLocker) (int, string, error) {
	var out, warn bytes.Buffer
	err := cleanUploadState(context.Background(), &out, &warn, os.Hostname, lock, id, false)
	if err != nil {
		return 0, warn.String(), err
	}
	return 1, warn.String(), nil
}

// cleanOld3159 is `resume clean`, of states over the default age.
func cleanOld3159(_ string, lock cleanLocker) (int, string, error) {
	var warn bytes.Buffer
	n, err := cleanOldStates(context.Background(), &warn, os.Hostname, lock, 24*time.Hour)
	return n, warn.String(), err
}

// cleanCompleted3159 is `resume clean --completed`.
func cleanCompleted3159(_ string, lock cleanLocker) (int, string, error) {
	var warn bytes.Buffer
	n, err := cleanCompletedStates(&warn, lock)
	return n, warn.String(), err
}

// TestResumeClean_DoesntMarkTheBudgetOfAnUploadARunCompletedBeforeTheTake
// pins #3159 review, round 2: an unfinished state, of an upload with a
// budget reservation, that its run completes just before the clean takes
// the lock is judged completed. Its state is removed, and its reservation
// isn't marked as one whose unfinished state is gone, which says no resume
// can finish the upload.
func TestResumeClean_DoesntMarkTheBudgetOfAnUploadARunCompletedBeforeTheTake(t *testing.T) {
	for _, tc := range []struct {
		name  string
		clean cleanForm3159
	}{{"resume clean ID", cleanByID3159}, {"resume clean", cleanOld3159}} {
		t.Run(tc.name, func(t *testing.T) {
			emptyHome(t)
			store := cleanStore(t)
			id := cleanID()
			savedState(t, id, "", time.Now().Add(-48*time.Hour))
			leftRun(t, store, id, "x")

			n, warn, err := tc.clean(id, beforeTake3159(completed3159(t)))
			require.NoError(t, err, warn)
			assert.Equal(t, 1, n, warn)
			assert.False(t, resume.StateExists(id), "a completed state is removed:\n%s", warn)
			assert.False(t, markedOf(t, store, id), "and the reservation of an upload just completed isn't marked:\n%s", warn)
		})
	}
}

// TestResumeClean_KeepsAStateThatNoLongerQualifiesOnTheFreshRead pins #3159
// review, round 2: a state that a run stores again just before the clean
// takes the lock, so it no longer meets the form's test, is kept, silently,
// and so is one gone by then, of which the ID form says so. None is
// counted, and no reservation is marked.
func TestResumeClean_KeepsAStateThatNoLongerQualifiesOnTheFreshRead(t *testing.T) {
	startedAgain := func(t *testing.T) func(string) {
		return storedAgain3159(t, func(s *resume.UploadState) { s.StartTime = time.Now() })
	}
	resumed := func(t *testing.T) func(string) {
		return storedAgain3159(t, func(s *resume.UploadState) { s.Completed = false })
	}
	for _, tc := range []struct {
		name  string
		clean cleanForm3159
		done  bool                          // the state as listed is completed
		write func(*testing.T) func(string) // the run's, just before the take
		gone  bool                          // the write removes the state
		named bool                          // the clean says it's gone: the ID form
	}{
		{"resume clean, a state started again since", cleanOld3159, false, startedAgain, false, false},
		{"resume clean --completed, a state resumed since", cleanCompleted3159, true, resumed, false, false},
		{"resume clean, a state removed since", cleanOld3159, false, removed3159, true, false},
		{"resume clean --completed, a state removed since", cleanCompleted3159, true, removed3159, true, false},
		{"resume clean ID, a state removed since", cleanByID3159, false, removed3159, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			emptyHome(t)
			store := cleanStore(t)
			id := cleanID()
			savedState(t, id, "", time.Now().Add(-48*time.Hour))
			if tc.done {
				completed3159(t)(id)
			}
			leftRun(t, store, id, "x")

			n, warn, err := tc.clean(id, beforeTake3159(tc.write(t)))
			if tc.named {
				require.ErrorIs(t, err, resume.ErrStateNotFound, "the ID form says it's gone:\n%s", warn)
				assert.Contains(t, err.Error(), id)
			} else {
				require.NoError(t, err, warn)
				assert.Empty(t, warn, "it skips it silently")
			}
			assert.Equal(t, 0, n, "%s\n%v", warn, err)
			assert.Equal(t, !tc.gone, resume.StateExists(id), "%s\n%v", warn, err)
			assert.False(t, markedOf(t, store, id), "no reservation is marked:\n%s\n%v", warn, err)
			if tc.gone {
				// #3170 review, round 7: the clean's take made the lock file,
				// and a state confirmed gone under the lock lets it go, as a
				// state the clean removed does.
				assert.NoFileExists(t, lockFile3159(t, id), "the lock file goes with a state confirmed gone:\n%s\n%v",
					warn, err)
			}
		})
	}
}
