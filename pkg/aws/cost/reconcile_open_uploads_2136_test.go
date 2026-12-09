package cost

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestManager_ReconcileOpenUploads pins #2136's question of the ledger: the
// uploads of the open entries recorded at a location, every project's, each
// once, whatever form of the location an entry or the caller gives. A
// closed entry's upload isn't one, nor is one recorded elsewhere or with no
// location.
func TestManager_ReconcileOpenUploads(t *testing.T) {
	store, _ := localTestStore(t)
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	ia := locatedEntry("a-ia", "p", config.StorageClassStandardIA, gib, gib, 1)
	ia.UploadID = a.UploadID // an --auto-tier upload's second class
	b := locatedEntry("b", "q", config.StorageClassStandard, gib, gib, 1)
	b.Location = testLocation + "/"
	closed := locatedEntry("c", "p", config.StorageClassStandard, gib, gib, 1)
	closed.Closes = []AccrualClose{{ID: "x", At: day(2027, 2, 1), Whole: true, Reason: CloseDelete}}
	other := locatedEntry("d", "p", config.StorageClassStandard, gib, gib, 1)
	other.Location = "s3://other/x"
	unlocated := locatedEntry("e", "p", config.StorageClassStandard, gib, gib, 1)
	unlocated.Location = ""
	seedAccrual(t, store, a, ia, b, closed, other, unlocated)
	m := testManager(t, store, nil)

	for _, loc := range []string{testLocation, testLocation + "/"} {
		assert.Equal(t, []string{"up-a", "up-b"}, m.ReconcileOpenUploads(loc), loc)
	}
	assert.Equal(t, []string{"up-d"}, m.ReconcileOpenUploads("s3://other/x"))
	assert.Empty(t, m.ReconcileOpenUploads("s3://nowhere"))
	assert.Empty(t, m.ReconcileOpenUploads(""), "no location is none")
	assert.Empty(t, m.ReconcileOpenUploads("not a location"))
}
