//go:build integration && unix

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSync_ARefusedVersionsLeftoversItCantRecordAreSaidUncounted pins #2050
// review round 1 (Low 2). When a refused sync's delete fails, what it leaves
// is recorded in the budget ledger (#2039), and its failure said "which the
// budget counts" whatever the record did: after a save that failed, which
// warned "cost tracking failed", too. It says the budget doesn't count them
// now.
func TestSync_ARefusedVersionsLeftoversItCantRecordAreSaidUncounted(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to a directory it can't write")
	}
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "p", "--volume", "1")
	dir := filepath.Dir(os.Getenv("CARGOSHIP_BUDGET_STORE"))
	prefix := fmt.Sprintf("refused-sync-record-2039-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2039 a\n", "b.txt": "cargoship-test 2039 b\n"})
	v1, parent := twoVersionSync(t, e, src, prefix)

	// A dataset prune compacts the parent while the sync stores its chunks,
	// and from then on the budget store can't be saved.
	prune := parentChanges[2].act(t, e, prefix, parent)
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	race := newParentRace(t, e, firstDataWrite(prefix, v1, parent), func() error {
		if err := os.Chmod(dir, 0o500); err != nil {
			return err
		}
		return prune()
	})
	denying, denied := deletesDeniedBefore(t, race.url)
	t.Setenv("AWS_ENDPOINT_URL", denying)
	touchFile(t, src, "b.txt", "cargoship-test 2039 b, version three\n", time.Now().Add(-30*time.Minute))
	err := runSyncCmd(t, e, src, prefix, "--project", "p")
	require.True(t, race.fired, "the sync never stored a data object")
	require.NoError(t, race.actErr)
	require.Error(t, err, "the parent check refuses the version")
	t.Log(err)
	require.Positive(t, denied.Load(), "the sync deletes what it stored")
	require.NoError(t, os.Chmod(dir, 0o700))

	id, left := e.refusedCycleObjects(t, prefix, v1, parent)
	require.NotEmpty(t, left)
	assert.NotContains(t, err.Error(), "which the budget counts")
	assert.Contains(t, err.Error(), fmt.Sprintf("The objects this sync stored are left under s3://%s/%s/uploads/%s/ (%d, ",
		e.bucket, prefix, id, len(left)))
	assert.Contains(t, err.Error(), ", which the budget doesn't count, as the warning above says), and nothing names them: ")
	assert.Empty(t, ledgerEntriesOf(t, id), "the record wasn't saved")
}
