//go:build integration

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestDelete_ANestedUploadClosesItsOwnEntry pins #2687 against the
// emulator. Upload B is stored under upload A's root, at
// <prefix>/uploads/<A>/nested. Deleting B took each of its objects for A's,
// the outermost upload its key may be an object of: it closed A's entries
// with them, A's STANDARD_IA one in part and the STANDARD one a reconcile
// had opened for B's manifest whole, and left B's entry open on data that
// was gone. B's entry records B's location, so its objects are B's.
func TestDelete_ANestedUploadClosesItsOwnEntry(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	outer, a := recordedUpload(t, e, "nest-2687", 6, 16<<10)
	nested := outer + "/uploads/" + a + "/nested"
	_, b := recordedUpload(t, e, nested, 6, 16<<10)
	closesOfA := map[string]int{}
	for _, en := range accrualEntryOf(t, a) {
		closesOfA[en.ID] = len(en.Closes)
	}

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+nested+"/uploads/"+b, "--yes", "--region", testRegion)
	require.NoError(t, err, out)

	for _, en := range accrualEntryOf(t, a) {
		var added []cost.AccrualClose
		if n := closesOfA[en.ID]; len(en.Closes) > n {
			added = en.Closes[n:]
		}
		assert.Empty(t, added, "A's %s entry isn't closed by B's deletion", en.Class)
	}
	assert.Empty(t, openEntriesOf(t, b), "B's entry is closed: its data is deleted:\n%s", out)
	for _, en := range accrualEntryOf(t, b) {
		if assert.NotEmpty(t, en.Closes, "B's %s entry", en.Class) {
			assert.Equal(t, cost.CloseDelete, en.Closes[len(en.Closes)-1].Reason)
		}
	}
}
