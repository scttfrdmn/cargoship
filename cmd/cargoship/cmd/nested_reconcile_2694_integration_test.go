//go:build integration

package cmd

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestBudgetReconcile_ANestedUploadsObjectsAreItsOwn pins #2694 against the
// emulator. Upload B is stored under upload A's root, at
// <prefix>/uploads/<A>/nested, as in #2687. The listing of A's location
// took each of B's objects for A's, the outermost upload its key is under,
// so reconcile measured A's entry with B's chunks in it, and opened a
// STANDARD entry of A's for B's manifest, while B's own entry, recorded at
// B's location, counted them too: the ledger counted B twice. B's entry
// records B's location, so its objects are B's, as the record of a
// deletion takes them (locatedOpenEntries, #2692).
func TestBudgetReconcile_ANestedUploadsObjectsAreItsOwn(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	outer, a := recordedUpload(t, e, "nest-2694", 6, 16<<10)
	require.Len(t, openEntriesOf(t, a), 1, "A has one entry, of its chunks")
	aBytes, aObjects := openSizeOf(openEntriesOf(t, a)[cargoconfig.StorageClassStandardIA])
	nested := outer + "/uploads/" + a + "/nested"
	_, b := recordedUpload(t, e, nested, 6, 16<<10) // measures both, with --apply

	for _, id := range []string{a, b} {
		m := e.manifestOf(t, map[string]string{a: outer, b: nested}[id], id)
		chunks := map[string]bool{}
		for _, c := range m.Chunks {
			chunks[c.S3Key] = true
		}
		open := openEntriesOf(t, id)
		var classes []cargoconfig.StorageClass
		for class := range open {
			classes = append(classes, class)
		}
		slices.Sort(classes)
		assert.Equal(t, []cargoconfig.StorageClass{cargoconfig.StorageClassStandardIA}, classes,
			"upload %s has one open entry, of its own chunks (no STANDARD one of the other's manifest)", id)
		_, objects := openSizeOf(open[cargoconfig.StorageClassStandardIA])
		assert.Equal(t, int64(len(chunks)), objects, "upload %s's entry counts its own chunks", id)
	}
	bytes, objects := openSizeOf(openEntriesOf(t, a)[cargoconfig.StorageClassStandardIA])
	assert.Equal(t, []int64{aBytes, aObjects}, []int64{bytes, objects}, "A's entry is measured at what A stores, as it was before B")
	assertReconciledClean(t, "after B")
}
