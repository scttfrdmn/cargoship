package cost

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestManager_UploadOpenSize pins the ledger's side of #2755: what the open
// entries of an upload that stand for its data count, summed, every
// project's and class's, of those recorded at one of the locations asked,
// in any form of it, or at none; and whether each counts stored bytes. A
// closed entry counts nothing, nor does a carried one, one of another
// upload, or one recorded elsewhere.
func TestManager_UploadOpenSize(t *testing.T) {
	store, _ := localTestStore(t)
	a := locatedEntry("a", "p", config.StorageClassStandard, 3*gib, 2*gib, 2)
	a.Closes = []AccrualClose{{ID: "cut", At: day(2027, 2, 1), StoredBytes: gib, Objects: 1, RemainingBytes: gib,
		RemainingObjects: 1, Reason: CloseReconcile}}
	ia := locatedEntry("a-ia", "q", config.StorageClassStandardIA, gib, gib, 1)
	ia.UploadID, ia.Location = a.UploadID, testLocation+"/"
	rooted := locatedEntry("a-rooted", "p", config.StorageClassStandard, gib, gib, 1)
	rooted.UploadID, rooted.Location = a.UploadID, "s3://b//p"
	unlocated := locatedEntry("a-none", "p", config.StorageClassStandard, gib, gib, 1)
	unlocated.UploadID, unlocated.Location = a.UploadID, ""
	elsewhere := locatedEntry("a-elsewhere", "p", config.StorageClassStandard, gib, gib, 1)
	elsewhere.UploadID, elsewhere.Location = a.UploadID, "s3://b/q"
	closed := locatedEntry("a-closed", "p", config.StorageClassStandard, gib, gib, 1)
	closed.UploadID = a.UploadID
	closed.Closes = []AccrualClose{{ID: "x", At: day(2027, 2, 1), Whole: true, Reason: CloseDelete}}
	carried := locatedEntry("a-carried", "p", config.StorageClassStandard, gib, gib, 1)
	carried.UploadID, carried.Origin = a.UploadID, AccrualCarried
	raw := locatedEntry("b", "p", config.StorageClassStandard, 5*gib, 0, 4) // on its raw size
	seedAccrual(t, store, a, ia, rooted, unlocated, elsewhere, closed, carried, raw)
	m := testManager(t, store, nil)

	// s3://b//p is s3://b/p, as every comparison of locations has it.
	for _, loc := range []string{testLocation, testLocation + "/", "s3://b//p"} {
		size, measured, ok := m.UploadOpenSize("up-a", loc)
		assert.True(t, ok, loc)
		assert.True(t, measured, loc)
		assert.Equal(t, ListedClass{Bytes: 4 * gib, Objects: 4}, size, "%s: a's cut entry, its IA one, its rooted one and its "+
			"unlocated one", loc)
	}
	size, _, ok := m.UploadOpenSize("up-a")
	assert.True(t, ok)
	assert.Equal(t, ListedClass{Bytes: gib, Objects: 1}, size, "the unlocated one alone")

	size, measured, ok := m.UploadOpenSize("up-b", testLocation)
	assert.True(t, ok)
	assert.False(t, measured, "priced on its raw size")
	assert.Equal(t, ListedClass{Bytes: 5 * gib, Objects: 4}, size)

	_, _, ok = m.UploadOpenSize("up-nowhere", testLocation)
	assert.False(t, ok)
	_, _, ok = m.UploadOpenSize("up-b", "not a location")
	assert.False(t, ok, "a location that isn't one is passed over")
}
