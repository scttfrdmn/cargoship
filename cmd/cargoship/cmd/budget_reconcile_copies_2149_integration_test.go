//go:build integration

package cmd

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestBudgetReconcile_CountsTheCopiesAStoppedRunLeftUnderThePrefixCleaned
// pins #2149 end to end. A direct upload under x//j stores its files at
// x//j/uploads/<id>/files/, and a run before #2052 of it that stopped left a
// copy of each at x/j/uploads/<id>/files/, which a resume with #2052 keeps
// and books (#2125). The emulator's bucket is versioned, so it keeps the two
// keys apart, each with its file's body (cleanedCopies2126). Here the upload
// is stored first, and books its files alone, and the copies are put there
// after. Reconcile counted the upload's files under x//j alone, found the
// entry agreed, and left the copies uncounted. It counts the copies of a.txt
// and b.txt now, so it corrects the entry to them. gone.txt, a copy of no
// file of it, which the resume deletes, is deleted first: one still stored
// holds the upload (#2160).
//
// #2157 review, M1: and the copy of wp/uploads/2024/c.txt, nested in an
// upload root below the upload's own that holds no manifest. The resume
// books a copy of its file in any root that holds none (cleanedLeftovers'
// sharedLeft), so a count without it booked it deleted while it stays
// billed. #2147's delete keeps a nested copy, and its record counts it.
func TestBudgetReconcile_CountsTheCopiesAStoppedRunLeftUnderThePrefixCleaned(t *testing.T) {
	e := newUploadEmulator(t)
	e.versioned2126(t)
	deletionStore(t)
	parent := fmt.Sprintf("reconcile-2149-%d", time.Now().UnixNano())
	prefix := parent + "//j"
	src := writeSourceTree(t, files2126)
	id := e.uploadedIDWith(t, src, prefix, "--force-direct-upload", "--project", "p")
	std := func() cost.AccrualEntry {
		t.Helper()
		open := openEntriesOf(t, id)
		require.Len(t, open, 1)
		return open[cargoconfig.StorageClassStandard]
	}
	booked := std()
	copies, kept := e.cleanedCopies2126(t, parent, id)
	require.Len(t, copies, 2)
	require.Len(t, kept, 2)
	// #2160: the resume deletes gone.txt, which is in no upload root below
	// the upload's own. One still stored is one a resume couldn't check the
	// roots of, or delete, and booked, so reconcile holds the upload on it.
	e.deleteKeys(t, kept[1])

	out, err := reconcileCLI(t, "p", "--apply")
	require.NoError(t, err, out)
	t.Log(out)
	assert.NotContains(t, out, "warning:")
	measured := std()
	require.NotEmpty(t, measured.Closes, "the entry is corrected to the size listed")
	last := measured.Closes[len(measured.Closes)-1]
	copied := len(files2126["a.txt"]) + len(files2126["b.txt"]) + len(files2126["wp/uploads/2024/c.txt"])
	assert.Equal(t, []int64{booked.PricedBytes() + int64(copied), booked.Objects + 3},
		[]int64{last.RemainingBytes, last.RemainingObjects}, "the files, and the copies of a.txt, b.txt and wp/uploads/2024/c.txt")

	out, err = reconcileCLI(t, "p", "--apply")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Nothing to change in the accrual ledger, so nothing was written to it.", "idempotent")
}
