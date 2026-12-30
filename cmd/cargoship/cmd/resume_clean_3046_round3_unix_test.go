//go:build unix

package cmd

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// lockStateDir makes the local resume state directory's entries
// unremovable until the test ends.
func lockStateDir(t *testing.T) {
	t.Helper()
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.Chmod(dir, 0o500))       //nolint:gosec // its entries can't be removed
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // as the state directory is made
}

// TestResumeClean_ClearsTheMarkOfAStateItCouldntRemove is the review's
// first: the mark is made before the state is removed, and a removal that
// failed left it, so the reservation said no resume could finish the
// upload, and to delete its data and release it, though its state was
// there to resume it. The mark of each state still there is cleared.
func TestResumeClean_ClearsTheMarkOfAStateItCouldntRemove(t *testing.T) {
	for _, form := range []string{"resume clean ID", "resume clean"} {
		t.Run(form, func(t *testing.T) {
			store := cleanStore(t)
			id := cleanID()
			savedState(t, id, "", time.Now().Add(-48*time.Hour))
			leftRun(t, store, id, "")
			lockStateDir(t)

			var err error
			if form == "resume clean ID" {
				err = cleanUploadState(context.Background(), io.Discard, io.Discard, os.Hostname, id, false)
			} else {
				_, _, err = cleanOld(os.Hostname, 24*time.Hour)
			}
			require.Error(t, err, "it couldn't remove the state")
			assert.True(t, resume.StateExists(id))
			assert.False(t, markedOf(t, store, id), "its state is there, so a resume can finish it")
		})
	}
}
