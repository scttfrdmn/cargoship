package cost

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestManager_ReconcileOpenSizes pins #2480's question of the ledger (#2496
// review, nit 5): what the open entries recorded at a location count there,
// by upload, summed by class, every project's, whatever form of the
// location an entry or the caller gives. An entry counts what its last
// close left, and one on its raw size counts that. A closed entry counts
// nothing, nor does one recorded elsewhere or with no location, and no
// location, or one that isn't one, is asked of none.
func TestManager_ReconcileOpenSizes(t *testing.T) {
	store, _ := localTestStore(t)
	a := locatedEntry("a", "p", config.StorageClassStandard, 3*gib, 2*gib, 2)
	a.Closes = []AccrualClose{{ID: "cut", At: day(2027, 2, 1), StoredBytes: gib, Objects: 1, RemainingBytes: gib,
		RemainingObjects: 1, Reason: CloseReconcile}}
	again := locatedEntry("a-again", "q", config.StorageClassStandard, gib, gib, 1)
	again.UploadID, again.Location = a.UploadID, testLocation+"/" // another project's, in the same class
	ia := locatedEntry("a-ia", "p", config.StorageClassStandardIA, gib, gib, 1)
	ia.UploadID = a.UploadID
	raw := locatedEntry("b", "p", config.StorageClassStandard, 5*gib, 0, 4) // on its raw size
	closed := locatedEntry("c", "p", config.StorageClassStandard, gib, gib, 1)
	closed.Closes = []AccrualClose{{ID: "x", At: day(2027, 2, 1), Whole: true, Reason: CloseDelete}}
	other := locatedEntry("d", "p", config.StorageClassStandard, gib, gib, 1)
	other.Location = "s3://other/x"
	unlocated := locatedEntry("e", "p", config.StorageClassStandard, gib, gib, 1)
	unlocated.Location = ""
	seedAccrual(t, store, a, again, ia, raw, closed, other, unlocated)
	m := testManager(t, store, nil)

	want := map[string]map[string]ListedClass{
		"up-a": {"STANDARD": {Bytes: 2 * gib, Objects: 2}, "STANDARD_IA": {Bytes: gib, Objects: 1}},
		"up-b": {"STANDARD": {Bytes: 5 * gib, Objects: 4}},
	}
	for _, loc := range []string{testLocation, testLocation + "/"} {
		assert.Equal(t, want, m.ReconcileOpenSizes(loc), loc)
	}
	assert.Equal(t, map[string]map[string]ListedClass{"up-d": {"STANDARD": {Bytes: gib, Objects: 1}}},
		m.ReconcileOpenSizes("s3://other/x"))
	assert.Empty(t, m.ReconcileOpenSizes("s3://nowhere"))
	assert.Nil(t, m.ReconcileOpenSizes(""), "no location is none")
	assert.Nil(t, m.ReconcileOpenSizes("not a location"))
}
