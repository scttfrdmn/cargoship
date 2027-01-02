package cmd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// lockFile3159 is the path of the lock file of upload id's runs, beside its
// state file in the state directory.
func lockFile3159(t *testing.T, id string) string {
	t.Helper()
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	return filepath.Join(dir, id+resume.LockExtension)
}

// saveState3159 saves an upload id's resume state, completed or not, whose
// first run started at started.
func saveState3159(t *testing.T, id string, done bool, started time.Time) {
	t.Helper()
	s := &resume.UploadState{UploadID: id, Bucket: "b", Prefix: "p", StartTime: started, TotalFiles: 1,
		Settings: &resume.UploadSettings{}}
	if done {
		s.CompletedFiles, s.Completed = 1, true
	}
	require.NoError(t, resume.SaveState(s))
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
}

// cleanForms3159 are the forms of `resume clean`, each with the state it
// removes: an unfinished one by its ID, one older than the default age,
// and a completed one.
var cleanForms3159 = []struct {
	name    string
	args    func(id string) []string
	done    bool
	started time.Duration // before now
}{
	{"resume clean ID", func(id string) []string { return []string{id} }, false, 0},
	{"resume clean", func(string) []string { return nil }, false, 48 * time.Hour},
	{"resume clean --completed", func(string) []string { return []string{"--completed"} }, true, 0},
}

// TestResumeClean_RemovesTheLockFileOfAnUploadItCleans pins #3159: a run
// that crashed leaves the lock file of its upload's runs,
// ~/.cargoship/state/<id>.lock, which no process holds, and `resume clean`
// removed the upload's state and left the file, until the upload ran
// again. It takes the lock now, as a run takes it, and removes the state
// and the lock file under it.
func TestResumeClean_RemovesTheLockFileOfAnUploadItCleans(t *testing.T) {
	for i, tc := range cleanForms3159 {
		t.Run(tc.name, func(t *testing.T) {
			id := fmt.Sprintf("20261231-3159c1ea0000000%d", i)
			saveState3159(t, id, tc.done, time.Now().Add(-tc.started))
			lock := lockFile3159(t, id)
			require.NoError(t, os.WriteFile(lock, []byte("host=gone pid=1 started=2026-12-31T00:00:00Z\n"), 0o600))

			out, err := runResumeClean(t, tc.args(id)...)
			require.NoError(t, err, out)
			assert.False(t, resume.StateExists(id), "the clean removes the state:\n%s", out)
			assert.NoFileExists(t, lock, "and the lock file a crashed run left:\n%s", out)
		})
	}
}

// TestResumeClean_KeepsTheStateAndLockFileOfAnUploadARunHolds pins #3159:
// removing the lock file of upload runs that a run holds would let a
// second run of the upload in, which the lock keeps out (#3137), so the
// clean takes each lock first. One a run under this state directory holds keeps the
// upload's state and its lock file, and the clean says so, naming the run's
// process. Named by its ID, the clean fails, exit 1, as for a state a
// budget reservation of a running upload keeps (#3046).
func TestResumeClean_KeepsTheStateAndLockFileOfAnUploadARunHolds(t *testing.T) {
	for i, tc := range cleanForms3159 {
		t.Run(tc.name, func(t *testing.T) {
			id := fmt.Sprintf("20261231-3159a1d0000000%d", i)
			saveState3159(t, id, tc.done, time.Now().Add(-tc.started))
			run, err := resume.LockUpload(id) // as a run of the upload under this state directory holds it
			require.NoError(t, err)
			t.Cleanup(func() { _ = run.Release() })

			out, err := runResumeClean(t, tc.args(id)...)
			if tc.name == "resume clean ID" {
				require.Error(t, err, out)
				assert.Equal(t, ExitError, ExitCode(err), "%v", err)
				out += err.Error()
			} else {
				require.NoError(t, err, out)
			}
			assert.Contains(t, out, "upload "+id)
			assert.Contains(t, out, "a run of it under this state directory ("+filepath.Dir(lockFile3159(t, id))+") is going")
			assert.Contains(t, out, fmt.Sprintf("pid %d", os.Getpid()), "it names the run's process")
			assert.True(t, resume.StateExists(id), "the clean keeps the state of an upload a run holds:\n%s", out)
			assert.FileExists(t, lockFile3159(t, id), "and its lock file:\n%s", out)
		})
	}
}

// TestResumeClean_KeepsTheStateOfAnUploadWhoseLockItCantTake pins #3159: a
// lock file this user can't open, as one a run of the upload under sudo
// left, can't tell whether that run is going, so the clean keeps the
// upload's state and the file, says why, and fails, exit 1, as for a state
// it couldn't remove (#2319).
func TestResumeClean_KeepsTheStateOfAnUploadWhoseLockItCantTake(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a mode keeps a file from its owner only on Unix, and never from root")
	}
	for i, tc := range cleanForms3159 {
		t.Run(tc.name, func(t *testing.T) {
			id := fmt.Sprintf("20261231-3159e0ac0000000%d", i)
			saveState3159(t, id, tc.done, time.Now().Add(-tc.started))
			lock := lockFile3159(t, id)
			require.NoError(t, os.WriteFile(lock, nil, 0o000))
			t.Cleanup(func() { _ = os.Remove(lock) })

			out, err := runResumeClean(t, tc.args(id)...)
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, out+err.Error(), "the lock of its runs under this state directory ("+filepath.Dir(lock)+") can't be taken")
			assert.True(t, resume.StateExists(id), "the clean keeps the state:\n%s", out)
			assert.FileExists(t, lock, "and the lock file:\n%s", out)
		})
	}
}

// TestResumeClean_KeepsTheLockFileOfAStateItKeeps pins #3170's review,
// round 4, rule E: `resume clean` and `resume clean --completed` take the
// lock of each upload's runs before they remove its state, and released
// it once done, which removed the lock file, of a state DeleteState kept
// too: one beside a parent snapshot a later release saved, which keeps
// both (keep.Check). The state was left, and its lock file removed. Each
// unlocks it now, and keeps the lock file, as `resume clean <id>` does.
func TestResumeClean_KeepsTheLockFileOfAStateItKeeps(t *testing.T) {
	for i, tc := range cleanForms3159[1:] {
		t.Run(tc.name, func(t *testing.T) {
			id := fmt.Sprintf("20261231-3170c1ea0000000%d", i)
			saveState3159(t, id, tc.done, time.Now().Add(-tc.started))
			dir, err := resume.GetStateDir()
			require.NoError(t, err)
			snap := filepath.Join(dir, id+resume.ParentSnapshotExtension)
			require.NoError(t, os.WriteFile(snap, []byte(`{"format_floor":"v0.99","upload_id":"parent"}`), 0o600))
			t.Cleanup(func() { _ = os.Remove(snap) })
			lock := lockFile3159(t, id)
			require.NoError(t, os.WriteFile(lock, []byte("host=gone pid=1 started=2026-12-31T00:00:00Z\n"), 0o600))
			t.Cleanup(func() { _ = os.Remove(lock) })

			out, err := runResumeClean(t, tc.args(id)...)
			require.Error(t, err, "the clean kept a state:\n%s", out)
			assert.True(t, resume.StateExists(id), "the state is kept, beside the later release's snapshot:\n%s", out)
			assert.FileExists(t, snap)
			assert.FileExists(t, lock, "and its lock file:\n%s", out)
		})
	}
}
