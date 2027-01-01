package cmd

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestLockDelete_TakesItsLocksSortedByUploadID pins #3202 review, round 2:
// two commands that take overlapping sets of the locks of runs, two prunes
// or a prune and a delete, take the locks they share in one order, sorted
// by upload ID (deleteLocks.take). Taken in the order each was given, a
// delete of b, with an upload a nested in its root, and a prune that takes
// a and then b could each take one and both be refused. With both held,
// the one a refusal names is the lesser ID's, whatever the order given, in
// the dry run too.
func TestLockDelete_TakesItsLocksSortedByUploadID(t *testing.T) {
	emptyHome(t)
	const a, b = "20261231-3186a0000000000a", "20261231-3186b0000000000b"
	for _, id := range []string{a, b} {
		run, err := resume.LockUpload(id) // as a run of each under this state directory holds it
		require.NoError(t, err)
		t.Cleanup(func() { _ = run.Release() })
	}
	for _, order := range [][]string{{b, a}, {a, b}} {
		var held *resume.UploadLockedError
		_, err := lockDelete(io.Discard, order[0], order[1:]...)
		require.ErrorAs(t, err, &held, "%v", order)
		assert.Equal(t, a, held.UploadID, "%v: the first lock it takes is the lesser ID's", order)
		require.ErrorAs(t, deleteLocked(order[0], order[1:]...), &held, "%v: the dry run", order)
		assert.Equal(t, a, held.UploadID, "%v: and the dry run's", order)
	}
}
