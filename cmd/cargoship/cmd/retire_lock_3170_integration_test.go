//go:build integration

package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestRetireCycleStates_TakesTheLockOfTheStatesRuns pins #3170 review,
// round 7, finding 6: a ghostship agent's retire of a failed cycle's state
// took no lock, so it removed the state of a `cargoship resume` of the
// upload that was going, and left a crashed cycle's lock file for good.
// The retire takes the lock of the upload's runs, as a clean does: one a
// run holds keeps the state, and its lock file, and the retire says why;
// a crashed cycle's lock file, which no process holds, goes with the state
// the retire removes.
func TestRetireCycleStates_TakesTheLockOfTheStatesRuns(t *testing.T) {
	e := newUploadEmulator(t)
	p := retireParams1924(t, e, "gs-lock-3170")
	save := func(t *testing.T) string {
		t.Helper()
		id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
		require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StartTime: time.Now(),
			SourceDir: p.sourcePath, Bucket: p.bucket, Prefix: p.prefix, Settings: &resume.UploadSettings{
				Cycle: resume.CycleGhostship, WriterID: p.writerID}}))
		t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard); _ = os.Remove(lockFile3159(t, id)) })
		ageStates1924(t, id) // saved more than retireQuietPeriod ago
		return id
	}
	retire := func(t *testing.T) []error {
		t.Helper()
		states, _, err := listFailedCycleStates()
		require.NoError(t, err)
		u, _, err := loadUnfinishedUploadsAt(filepath.Join(t.TempDir(), "unfinished-uploads.json"))
		require.NoError(t, err)
		_, errs := retireCycleStates(context.Background(), cycleRun{p: p, completed: true}, states, u, time.Now(),
			func(id string) error { return resume.DeleteStateNoting(id, resume.NotesTo(io.Discard)) })
		return errs
	}

	t.Run("a run holds it", func(t *testing.T) {
		id := save(t)
		held, err := resume.LockUpload(id) // a `cargoship resume` of it, going
		require.NoError(t, err)
		t.Cleanup(func() { _ = held.Release() })

		errs := retire(t)
		assert.True(t, resume.StateExists(id), "the state of the run that is going is kept")
		assert.FileExists(t, lockFile3159(t, id), "with its lock file")
		require.Len(t, errs, 1, "the retire says why: %v", errs)
		assert.ErrorContains(t, errs[0], "keep the resume state of failed cycle "+id+": a run of it ")
		assert.ErrorContains(t, errs[0], "holds the lock of its runs, "+lockFile3159(t, id))
		assert.ErrorContains(t, errs[0], "a later cycle retires it once that run is over")
		_, err = resume.LockUpload(id)
		var locked *resume.UploadLockedError
		assert.ErrorAs(t, err, &locked, "the run holds its lock still")
	})
	t.Run("a crashed cycle's lock file", func(t *testing.T) {
		id := save(t)
		l, err := resume.LockUpload(id)
		require.NoError(t, err)
		require.NoError(t, l.Unlock()) // as the cycle that crashed leaves it

		errs := retire(t)
		assert.Empty(t, errs)
		assert.False(t, resume.StateExists(id), "the state is retired")
		assert.NoFileExists(t, lockFile3159(t, id), "and its lock file goes with it")
	})
}
