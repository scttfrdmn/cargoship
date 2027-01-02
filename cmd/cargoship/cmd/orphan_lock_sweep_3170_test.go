package cmd

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestOrphanSweeps_RemoveALockFileNoStateIsLeftFor pins #3170 review,
// round 7, finding 6, at each sweep of what a state's removal leaves, the
// ones that sweep the parent snapshots no state is left for: `resume
// clean`, `resume clean --completed` and a ghostship agent's sweep. A run
// that crashed leaves its upload's lock file, which no process holds, and
// none of them removed it once no state was left for it. Each removes it
// now, under its lock, and keeps the lock file of a run that is going,
// which holds it.
func TestOrphanSweeps_RemoveALockFileNoStateIsLeftFor(t *testing.T) {
	for i, s := range []struct {
		name string
		run  func(t *testing.T) string
	}{
		{"resume clean", func(t *testing.T) string {
			out, err := runResumeClean(t)
			require.NoError(t, err, out)
			return out
		}},
		{"resume clean --completed", func(t *testing.T) string {
			out, err := runResumeClean(t, "--completed")
			require.NoError(t, err, out)
			return out
		}},
		{"an agent's sweep", func(t *testing.T) string {
			var log bytes.Buffer
			sweepOrphanedSnapshots(slog.New(slog.NewJSONHandler(&log, nil)))
			return log.String()
		}},
	} {
		t.Run(s.name, func(t *testing.T) {
			crashed, running := fmt.Sprintf("20270102-3170a1c0000%d1", i), fmt.Sprintf("20270102-3170a1c0000%d2", i)
			l, err := resume.LockUpload(crashed)
			require.NoError(t, err)
			require.NoError(t, l.Unlock()) // as a run that crashed leaves it
			lock := lockFile3159(t, crashed)
			t.Cleanup(func() { _ = os.Remove(lock) })
			held, err := resume.LockUpload(running) // a run of it, going, before its first save
			require.NoError(t, err)
			t.Cleanup(func() { _ = held.Release() })

			out := s.run(t)
			assert.NoFileExists(t, lock, "the crashed run's lock file, no state left for it:\n%s", out)
			assert.FileExists(t, lockFile3159(t, running), "the lock file of the run that holds it:\n%s", out)
			_, err = resume.LockUpload(running)
			var locked *resume.UploadLockedError
			assert.ErrorAs(t, err, &locked, "the run holds its lock still")
		})
	}
}
