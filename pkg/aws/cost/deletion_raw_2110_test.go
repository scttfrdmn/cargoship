package cost

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// rawDeletion is a resume's deletion of 4096 raw bytes in 1 object of
// "up-r", in GLACIER_IR, leaving 300 raw bytes in 2: a close in raw bytes
// (DeletedClass.Raw), as recordResumeCost gives one of a class recorded on
// its raw size.
func rawDeletion() AccrualDeletion {
	return partialDeletion("up-r", CloseDelete, map[string]DeletedClass{
		"GLACIER_IR": {DeletedBytes: 4096, DeletedObjects: 1, RemainingBytes: 300, RemainingObjects: 2, Raw: true}})
}

// TestPlanDeletion_ARawCloseLeavesItsEntryRaw pins #2115 review's Medium at
// the ledger, with aff52d6's probe: an entry of 4396 raw bytes in 3 objects,
// not measured, that a resume closes 4096 B / 1 object of, leaving 300 B / 2.
// Any partial close made an entry read as measured (AccrualEntry.measured),
// so it accrued on its raw 300 B as if a listing had measured them, and a
// reconcile that listed what S3 stores of them, 200 B in the 2 objects,
// booked 100 B deleted, with early deletion, though nothing was. A close in
// raw bytes leaves the entry on its raw size now: the reconcile measures it,
// nothing deleted, and nothing written since its Start, whether S3 stores
// less of what is left than its raw size or more.
func TestPlanDeletion_ARawCloseLeavesItsEntryRaw(t *testing.T) {
	e := locatedEntry("r", "p", config.StorageClassGlacierIR, 4396, 0, 3)
	l, rep := deletionOf(t, rawDeletion(), deletionAt, e)
	require.Equal(t, []DeletionCode{DeletionPartial}, closedCodes(rep))
	assert.Positive(t, rep.Closed[0].EarlyDeletion.NetCost, "what it deleted books the rest of its minimum")
	got := entryByID(t, l, "r")
	require.Len(t, got.Closes, 1)
	assert.True(t, got.Closes[0].Raw, "the close is in raw bytes")
	assert.False(t, got.measured(), "the entry stays on its raw size")
	bytes, objects, open := got.openSize()
	assert.Equal(t, []int64{300, 2}, []int64{bytes, objects}, "what is left, raw")
	assert.True(t, open)

	// What S3 stores of the 2 objects left: less than their raw 300 B, or,
	// for data that doesn't compress, a little more. written() compares
	// bytes only once the entry is measured, so a listing that measures it
	// at more than its raw remainder writes nothing new: with the raw close
	// read as measuring it, it dated the entry's data to the reconcile
	// (#2115 review, round 2).
	for _, tc := range []struct {
		name   string
		stored int64
	}{
		{name: "it compressed", stored: 200},
		{name: "it didn't compress", stored: 310},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, rrep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{
				"up-r": {Data: dataIn("GLACIER_IR", tc.stored, 2), Manifest: true}})}}, l.Entries...)
			require.Len(t, rrep.Changes, 1, "%+v", rrep)
			c := rrep.Changes[0]
			assert.Equal(t, ReconcileResized, c.Code)
			assert.Contains(t, c.Detail, "measured: it was priced on its raw size")
			assert.Zero(t, c.DeletedBytes, "nothing deleted")
			assert.Zero(t, c.DeletedObjects)
			assert.Zero(t, c.EarlyDeletion)
			measured := entryByID(t, out, "r")
			assert.True(t, measured.measured(), "the listing measures it")
			assert.Equal(t, e.Start.UTC(), measured.written(), "nothing new was written")
		})
	}
}

// TestPlanDeletion_ARawCloseClosesItsShareOfAMeasuredEntry: a close in raw
// bytes can't be compared with what a listing measured, so an entry measured
// since the resume recorded it, by a reconcile between the record and the
// deletion, is closed by the share of its raw size it deleted, in each
// dimension, and stays measured.
func TestPlanDeletion_ARawCloseClosesItsShareOfAMeasuredEntry(t *testing.T) {
	e := locatedEntry("r", "p", config.StorageClassGlacierIR, 4396, 2198, 4)
	l, rep := deletionOf(t, rawDeletion(), deletionAt, e)
	require.Equal(t, []DeletionCode{DeletionPartial}, closedCodes(rep))
	got := entryByID(t, l, "r")
	assert.True(t, got.measured())
	bytes, objects, _ := got.openSize()
	assert.Equal(t, []int64{150, 3}, []int64{bytes, objects}, "300/4396 of its bytes, 2/3 of its objects (rounded)")
}

// TestAccrualClose_ARawCloseIsPartial: a whole close closes all of the entry,
// so it has no raw sizes; and a deletion in raw bytes names no balance
// chunks, whose sizes are listed ones.
func TestAccrualClose_ARawCloseIsPartial(t *testing.T) {
	c := AccrualClose{ID: "c", At: deletionAt, Whole: true, Raw: true, Reason: CloseDelete}
	assert.ErrorContains(t, c.validate(), "a whole close has no raw sizes")

	d := rawDeletion()
	d.Chunks = []DeletedChunk{{ListedChunk: ListedChunk{ID: 1, Class: "GLACIER_IR", Bytes: 10}, Deleted: true}}
	_, _, err := planDeletion(AccrualLedger{Entries: []AccrualEntry{locatedEntry("r", "p", config.StorageClassGlacierIR, 4396, 0, 3)}},
		d, deletionAt)
	assert.ErrorContains(t, err, "a deletion in raw bytes names no balance chunks")
}
