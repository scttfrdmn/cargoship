package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

// crashedRunsLock writes the lock file of upload id's runs that a crashed
// run left, which no process holds, and returns its path.
func crashedRunsLock(t *testing.T, id string) string {
	t.Helper()
	lock := lockFile3159(t, id)
	require.NoError(t, os.WriteFile(lock, []byte("host=gone pid=1 started=2026-12-31T00:00:00Z\n"), 0o600))
	t.Cleanup(func() { _ = os.Remove(lock) })
	return lock
}

// keptWithItsLock asserts that upload id's state is kept, with its lock
// file, lock, and that the clean released the lock of its runs: a run of
// the upload takes it.
func keptWithItsLock(t *testing.T, id, lock, out string) {
	t.Helper()
	assert.True(t, resume.StateExists(id), "the state is kept:\n%s", out)
	assert.FileExists(t, lock, "and its lock file, as the state is there:\n%s", out)
	l, err := resume.LockUpload(id)
	require.NoError(t, err, "the clean released the lock of its runs")
	require.NoError(t, l.Unlock())
}

// TestResumeClean_KeepsTheLockFileOfAStateWhoseMarkFails pins #3170
// review, round 4, rule E: a clean whose mark of its unfinished states'
// reservations fails (markRemovedStates: here, no host name) keeps every
// state it chose, and failed, but released the locks it took of their
// runs on the way out, which removed each lock file, of a state left in
// place. `resume clean` kept the completed states it chose too, so it
// removed their lock files as well. It unlocks each now, and keeps the
// lock files.
func TestResumeClean_KeepsTheLockFileOfAStateWhoseMarkFails(t *testing.T) {
	noHost := func() (string, error) { return "", errors.New("no host name") }
	t.Run("resume clean ID", func(t *testing.T) {
		cleanStore(t)
		id := cleanID()
		savedState(t, id, "", time.Now().Add(-48*time.Hour))
		lock := crashedRunsLock(t, id)

		err := cleanUploadState(context.Background(), io.Discard, io.Discard, noHost, cleanLock, id, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "host name")
		keptWithItsLock(t, id, lock, err.Error())
	})
	t.Run("resume clean", func(t *testing.T) {
		cleanStore(t)
		unfinished, done := cleanID(), cleanID()
		savedState(t, unfinished, "", time.Now().Add(-48*time.Hour))
		saveState3159(t, done, true, time.Now())
		locks := map[string]string{unfinished: crashedRunsLock(t, unfinished), done: crashedRunsLock(t, done)}

		out, n, err := cleanOld(noHost, 24*time.Hour)
		require.Error(t, err, out)
		assert.Contains(t, err.Error(), "kept every resume state, removing none")
		assert.Zero(t, n)
		for name, id := range map[string]string{"the unfinished state": unfinished, "the completed state": done} {
			t.Run(name, func(t *testing.T) { keptWithItsLock(t, id, locks[id], out+err.Error()) })
		}
	})
}

// TestResumeClean_KeepsTheLockFileOfAStateARunsReservationHolds pins #3170
// review, round 4, rule E: a state whose reservation a run on this machine
// holds says to resume its upload, and the clean keeps it (#3046 review,
// round 3), but released the lock it took of the upload's runs, which
// removed the lock file of the state it left. It unlocks it now, and keeps
// the lock file.
func TestResumeClean_KeepsTheLockFileOfAStateARunsReservationHolds(t *testing.T) {
	for _, form := range []string{"resume clean ID", "resume clean"} {
		t.Run(form, func(t *testing.T) {
			store := cleanStore(t)
			id := cleanID()
			savedState(t, id, "", time.Now().Add(-48*time.Hour))
			h := heldRun(t, store, id, "")
			defer endBudgetHold(io.Discard, h)
			lock := crashedRunsLock(t, id)

			var out string
			if form == "resume clean ID" {
				err := cleanUploadState(context.Background(), io.Discard, io.Discard, os.Hostname, cleanLock, id, false)
				require.Error(t, err, "the state it was asked to remove is kept")
				out = err.Error()
			} else {
				var err error
				out, _, err = cleanOld(os.Hostname, 24*time.Hour)
				require.NoError(t, err, out)
			}
			assert.Contains(t, out, "may still be running, or may have crashed")
			keptWithItsLock(t, id, lock, out)
		})
	}
}

// TestResumeClean_KeepsTheLockFileOfAStateItCantRemove pins #3170 review,
// round 4, rule E, of `resume clean <id>`: a state it couldn't remove is
// left, and its lock file was removed with the lock's release, as only a
// later release's state kept it. Here the state's file is a directory
// that isn't empty, so it can't be read, and the clean, as asked, removes
// it anyway, and can't.
func TestResumeClean_KeepsTheLockFileOfAStateItCantRemove(t *testing.T) {
	cleanStore(t)
	id := cleanID()
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	state := filepath.Join(dir, id+resume.StateFileExtension)
	require.NoError(t, os.MkdirAll(filepath.Join(state, "in"), 0o700))
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	lock := crashedRunsLock(t, id)

	err = cleanUploadState(context.Background(), io.Discard, io.Discard, os.Hostname, cleanLock, id, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("remove the resume state of upload %s", id))
	assert.DirExists(t, state, "it couldn't be removed")
	assert.FileExists(t, lock, "so its lock file is kept:\n%s", err)
	l, err := resume.LockUpload(id)
	require.NoError(t, err, "and the clean released the lock of its runs")
	require.NoError(t, l.Unlock())
}

// TestResumeClean_KeepsTheLockFileOfAStateTheReadUnderTheLockKeeps pins
// #3170 review, round 6: each form of `resume clean` but the ID's reads a
// state again under the lock of its runs (cleanLocks.fresh), and released
// the lock, which removed the lock file, for every outcome it skipped but a
// later release's state: one the read found below the floor, damaged, or
// no longer chosen. The state was kept, and its lock file gone. A lock file
// goes now only with a state the clean removed.
func TestResumeClean_KeepsTheLockFileOfAStateTheReadUnderTheLockKeeps(t *testing.T) {
	rewrite := func(edit func(m map[string]json.RawMessage) []byte) func(t *testing.T, path string) {
		return func(t *testing.T, path string) {
			data, err := os.ReadFile(path) // #nosec G304 -- the test's own state
			require.NoError(t, err)
			var m map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &m))
			require.NoError(t, os.WriteFile(path, edit(m), 0o600))
		}
	}
	for _, d := range []struct {
		name string
		do   func(t *testing.T, path string)
	}{
		{"below the floor (no format_floor)", rewrite(func(m map[string]json.RawMessage) []byte {
			delete(m, "format_floor")
			data, _ := json.Marshal(m)
			return data
		})},
		{"damaged ({)", func(t *testing.T, path string) { require.NoError(t, os.WriteFile(path, []byte("{"), 0o600)) }},
		{"no longer chosen (resumed since)", rewrite(func(m map[string]json.RawMessage) []byte {
			m["completed"] = json.RawMessage("false")
			m["start_time"], _ = json.Marshal(time.Now())
			data, _ := json.Marshal(m)
			return data
		})},
	} {
		for i, form := range []struct {
			name  string
			clean func(lock cleanLocker) (string, error)
		}{
			{"resume clean --completed", func(lock cleanLocker) (string, error) {
				var warn bytes.Buffer
				_, err := cleanCompletedStates(&warn, lock)
				return warn.String(), err
			}},
			{"resume clean", func(lock cleanLocker) (string, error) {
				var warn bytes.Buffer
				_, err := cleanOldStates(context.Background(), &warn, os.Hostname, lock, 24*time.Hour)
				return warn.String(), err
			}},
		} {
			t.Run(form.name+", "+d.name, func(t *testing.T) {
				cleanStore(t)
				id := fmt.Sprintf("20261231-3170f0e5000%d%02d", i, len(d.name))
				saveState3159(t, id, true, time.Now().Add(-48*time.Hour))
				dir, err := resume.GetStateDir()
				require.NoError(t, err)
				state := filepath.Join(dir, id+resume.StateFileExtension)
				t.Cleanup(func() { _ = os.Remove(state) })
				lock := crashedRunsLock(t, id)

				out, err := form.clean(beforeTake3159(func(string) { d.do(t, state) }))
				if err != nil {
					out += err.Error()
				}
				assert.FileExists(t, state, "the state is kept:\n%s", out)
				assert.FileExists(t, lock, "and its lock file:\n%s", out)
				l, err := resume.LockUpload(id)
				require.NoError(t, err, "the clean released the lock of its runs")
				require.NoError(t, l.Unlock())
			})
		}
	}
}
