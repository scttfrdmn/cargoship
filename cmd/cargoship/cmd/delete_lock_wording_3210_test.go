package cmd

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestLockDelete_AnIDNoRunTakesNamesTheStateDirectory pins #3210, round 2:
// a delete, or a prune, goes on without the lock of the runs of an upload
// whose ID no run takes a lock of (resume.ValidateUploadID), with a
// warning. That warning said the lock was of the runs "on this machine",
// split across two lines of source, so round 1's search missed it. The
// lock is a file in the state directory, so it keeps out only the runs
// under it: the warning names that directory, and says nothing of a
// machine.
func TestLockDelete_AnIDNoRunTakesNamesTheStateDirectory(t *testing.T) {
	home := emptyHome(t)
	state := filepath.Join(home, ".cargoship", "state")
	const id = "a..b"
	require.ErrorIs(t, resume.ValidateUploadID(id), resume.ErrInvalidUploadID)

	var deleteWarn bytes.Buffer
	_, err := lockDelete(&deleteWarn, id)
	require.NoError(t, err, "no run of an upload of this ID holds a lock")

	var pruneWarn bytes.Buffer
	_, lockErr := resume.LockUpload(id)
	require.True(t, errors.Is(lockErr, resume.ErrInvalidUploadID), "%v", lockErr)
	require.NoError(t, deleteLockRefusal(&pruneWarn, pruneScope("ds", "nothing was changed", nil), id, lockErr))

	for name, warn := range map[string]string{"delete": deleteWarn.String(), "prune": pruneWarn.String()} {
		assert.Contains(t, warn, "goes on without the lock of the runs of", name)
		assert.Contains(t, warn, " under this state directory ("+state+"): no run takes a lock of that ID", name)
		assert.NotContains(t, warn, "machine", name)
	}
}
