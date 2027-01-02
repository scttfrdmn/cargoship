package cmd

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// #3166 review round 3. A later release's refusal (floor.ErrNewer) never
// says to remove what it refuses, and nothing removes it; only one a
// release before v0.58.0 wrote (floor.ErrBelow) gets the way on of removing
// it or moving it aside. And a floor refusal found at any point, a read
// under a lock included, is a refusal: it is named, and the command exits 1.

// laterMark is a later release's format floor.
const laterMark = "v0.59"

// asFloorFile rewrites the JSON file at path as a release whose floor is
// mark wrote it: "" for v0.57.0, which wrote none, and returns what it
// wrote.
func asFloorFile(t *testing.T, path, mark string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own file
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	require.Contains(t, fields, floor.Key, "what this build saves carries the floor")
	delete(fields, floor.Key)
	if mark != "" {
		fields[floor.Key] = json.RawMessage(`"` + mark + `"`)
	}
	data, err = json.Marshal(fields)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return data
}

// asV059File rewrites the JSON file at path as a later release, v0.59,
// wrote it.
func asV059File(t *testing.T, path string) []byte {
	t.Helper()
	return asFloorFile(t, path, laterMark)
}

// stateFileOf is the local resume state file of upload id, in the state
// directory of this test's HOME.
func stateFileOf(t *testing.T, id string) string {
	t.Helper()
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	return filepath.Join(dir, id+resume.StateFileExtension)
}

// readFile3166 is the file at path.
func readFile3166(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own file
	require.NoError(t, err)
	return string(data)
}

// TestResume_ALaterReleasesStateIsKeptByEveryForm pins #3166 review round
// 3, finding 1: a local resume state a later release saved was named, by
// `resume list` and the `resume clean` forms, with `cargoship resume clean
// <id>`, which took it for a file it couldn't read, and removed it, a state
// that release reads, with its lock file, and marked its upload's budget
// reservation as one no resume can finish. Each form now names its file,
// says to upgrade, and exits 1, and the state, its lock file and its
// reservation are as they were.
func TestResume_ALaterReleasesStateIsKeptByEveryForm(t *testing.T) {
	for _, tc := range []struct {
		name string
		args func(id string) []string
	}{
		{"resume list", func(string) []string { return []string{"list"} }},
		{"resume clean", func(string) []string { return []string{"clean"} }},
		{"resume clean --older-than", func(string) []string { return []string{"clean", "--older-than", "1h"} }},
		{"resume clean --completed", func(string) []string { return []string{"clean", "--completed"} }},
		{"resume clean ID", func(id string) []string { return []string{"clean", id} }},
		// #3166 review round 4: and `resume <id>`, which named no file.
		{"resume ID", func(id string) []string { return []string{id} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			emptyHome(t)
			store := cleanStore(t)
			id := cleanID()
			savedState(t, id, "", time.Now().Add(-48*time.Hour))
			leftRun(t, store, id, "x")
			path := stateFileOf(t, id)
			before := string(asV059File(t, path))
			lockFile := lockFileOf(t, id)
			require.NoError(t, os.WriteFile(lockFile, nil, 0o600), "the lock file a run that crashed left")
			reservations := len(reservationsOf(t, store, id))
			require.Positive(t, reservations)

			out, err := runResume3166(t, tc.args(id)...)
			require.Error(t, err, "%v of a later release's state:\n%s", tc.args(id), out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.ErrorIs(t, err, floor.ErrNewer)
			assert.Contains(t, err.Error(), "upgrade cargoship to read it; its file, "+path+", is kept as it is")
			assert.NotContains(t, err.Error(), "cargoship resume clean", "nothing says to remove it")
			assert.NotContains(t, out, "removing it anyway")

			assert.Equal(t, before, readFile3166(t, path), "the state is as it was:\n%s", out)
			assert.FileExists(t, lockFile, "and its lock file")
			assert.Len(t, reservationsOf(t, store, id), reservations, "and its reservation")
			assert.False(t, markedOf(t, store, id), "which isn't marked as one no resume can finish:\n%s", out)
		})
	}
}

// TestResumeClean_RefusesAStateTheFloorRefusesOnTheReadUnderTheLock pins
// #3166 review round 3, finding 2: a state stored again, just before the
// clean takes the lock of its upload's runs, by a release the format floor
// refuses, was kept on the read made holding the lock (#3159) with a
// warning alone, and the clean exited 0. Each form now names it, with the
// way on the floor's refusal gives, and fails, exit 1, and removes nothing:
// the state is as that release stored it, and no reservation is marked.
// The ID form removes one a release before v0.58.0 saved, as its way on
// says, so only a later release's is its case.
//
// #3166 review round 4: and of a later release's state, each form keeps the
// lock file too, which that release's runs take: releasing the lock, on the
// way out, removed it.
func TestResumeClean_RefusesAStateTheFloorRefusesOnTheReadUnderTheLock(t *testing.T) {
	for _, tc := range []struct {
		name  string
		clean cleanForm3159
		done  bool   // the state as listed is completed
		mark  string // the floor of the release that stores it again
	}{
		{"resume clean, v0.57.0", cleanOld3159, false, ""},
		{"resume clean, a later release", cleanOld3159, false, laterMark},
		{"resume clean --completed, v0.57.0", cleanCompleted3159, true, ""},
		{"resume clean --completed, a later release", cleanCompleted3159, true, laterMark},
		{"resume clean ID, a later release", cleanByID3159, false, laterMark},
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
			path := stateFileOf(t, id)
			lockFile := lockFileOf(t, id)
			var stored string
			write := func(string) {
				stored = string(asFloorFile(t, path, tc.mark))
				require.NoError(t, os.WriteFile(lockFile, nil, 0o600), "the lock file of that release's run")
			}

			n, warn, err := tc.clean(id, beforeTake3159(write))
			require.Error(t, err, "a clean went on past a state the floor refused:\n%s", warn)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "the resume state of upload "+id+": ")
			assert.Contains(t, err.Error(), path, "the refusal names its file")
			if tc.mark == "" {
				assert.ErrorIs(t, err, floor.ErrBelow)
				assert.Contains(t, err.Error(), floor.Message+"; its file is "+path+", which `cargoship resume clean "+id+
					"` removes")
			} else {
				assert.ErrorIs(t, err, floor.ErrNewer)
				assert.Contains(t, err.Error(), "upgrade cargoship to read it; its file, "+path+", is kept as it is")
				assert.NotContains(t, err.Error(), "cargoship resume clean", "nothing says to remove it")
				assert.FileExists(t, lockFile, "and its lock file is kept, as the format doc says")
			}
			assert.Equal(t, 0, n, "%s\n%v", warn, err)
			assert.Equal(t, stored, readFile3166(t, path), "the state is as that release stored it:\n%s", warn)
			assert.False(t, markedOf(t, store, id), "no reservation is marked:\n%s\n%v", warn, err)
		})
	}
}

// TestSkippedState_NamesAStateTheFloorRefusedByTheFloor pins #3166 review
// round 3, for what passes over a state rather than reading it as input,
// as `upload` and `create` do, which warn of it (warnSkippedStates), and a
// ghostship agent's cycle, which logs it (logSkippedState): each named one
// the format floor refused as one it couldn't read, with `cargoship resume
// clean <id>`, one a later release saved too. Each names it by the floor
// now, with its file and the way on from it.
func TestSkippedState_NamesAStateTheFloorRefusedByTheFloor(t *testing.T) {
	for _, tc := range []struct {
		name, mark string
		way        func(id string) string
	}{
		{"v0.57.0", "", func(id string) string {
			return floor.Message + "; its file is " + stateFileOf(t, id) + ", which `cargoship resume clean " + id +
				"` removes"
		}},
		{"a later release", laterMark, func(id string) string {
			return "upgrade cargoship to read it; its file, " + stateFileOf(t, id) + ", is kept as it is"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			emptyHome(t)
			id := cleanID()
			savedState(t, id, "", time.Now())
			asFloorFile(t, stateFileOf(t, id), tc.mark)
			_, skipped, err := resume.ListStates()
			require.NoError(t, err)
			require.Len(t, skipped, 1)

			var warn bytes.Buffer
			warnSkippedStates(&warn, skipped)
			assert.Contains(t, warn.String(), "the format floor refused a local resume state, so it is skipped: "+
				"the resume state of upload "+id+": ")
			assert.Contains(t, warn.String(), tc.way(id))
			assert.NotContains(t, warn.String(), "can't be read")
			if tc.mark != "" {
				assert.NotContains(t, warn.String(), "cargoship resume clean", "nothing says to remove a later release's state")
			}

			// The record's fields, decoded, as a text handler escapes the
			// backslashes of a Windows path.
			var log bytes.Buffer
			logSkippedState(slog.New(slog.NewJSONHandler(&log, nil)), skipped[0])
			var rec map[string]any
			require.NoError(t, json.Unmarshal(log.Bytes(), &rec), log.String())
			assert.Equal(t, "the format floor refused a local resume state, so it is skipped", rec["msg"])
			assert.Equal(t, id, rec["upload_id"])
			logged, _ := rec["err"].(string)
			assert.Contains(t, logged, tc.way(id), "the log names its file, and the way on")
			assert.NotContains(t, log.String(), "can't be read")
		})
	}
}
