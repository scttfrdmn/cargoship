package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// TestPlanReconcile_AnOuterEntryThatCountedANestedUpload pins the #2718
// review's second and third findings, as round 3 settles them. Upload A is
// at s3://b/nest, and upload B is stored inside A's root, at
// nest/uploads/A/nested: B's chunk was written on 02-18, and B's entry
// recorded on 02-20. A's entry counts B's chunk, as a reconcile's
// correction of it measured it (300 B in 2 objects), and the listing of
// A's location now leaves B's chunk out (ListedUpload.Nested), as this
// build lists it.
//
// Whenever that correction was made, while B was storing its chunk
// (02-19), after B's entry was recorded, by a release before v0.55.0
// (02-25), or before B's chunk was written (02-17), the cut is booked as
// deleted, with its early deletion, and the reason names B's chunk. Where
// A's entry did count it, that errs high, once. The ledger records no
// listing that would tell the cases apart (#2729), and taking a cut for a
// count that moved where it wasn't one booked a deletion of A's own data
// with no early deletion (rounds 1 to 3: clock skew, a re-pricing, an
// adoption dated from its first sighting).
func TestPlanReconcile_AnOuterEntryThatCountedANestedUpload(t *testing.T) {
	const nest, nested = "s3://b/nest", "s3://b/nest/uploads/A/nested"
	ia := config.StorageClassStandardIA
	on := func(d int) time.Time { return day(2027, 2, d) }
	for _, tc := range []struct {
		name     string
		measured time.Time
	}{
		{"measured while B was storing it", on(19)},
		{"measured after B's entry was recorded: the upgrade ledger", on(25)},
		{"measured before B's chunk was written", on(17)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testEntry("A", "p", ia, 100, 1, on(15))
			a.UploadID, a.Location, a.StoredBytes, a.MinDays = "A", nest, 100, pricingfallback.MinStorageDays(ia)
			a.Closes = []AccrualClose{{ID: "measured", At: tc.measured, RemainingBytes: 300, RemainingObjects: 2, Reason: CloseReconcile}}
			b := testEntry("B", "p", ia, 200, 1, on(20))
			b.UploadID, b.Location, b.StoredBytes, b.MinDays = "B", nested, 200, pricingfallback.MinStorageDays(ia)
			written := on(18)
			listings := []ReconcileListing{
				listingAt(nest, map[string]ListedUpload{"A": {Data: datedAt(dataIn(string(ia), 100, 1), on(15), on(15)), Manifest: true,
					Newest: on(15), Nested: []ListedNested{{Upload: "B", Location: nested, Class: string(ia), Bytes: 200}}}}),
				listingAt(nested, map[string]ListedUpload{"B": {Data: datedAt(dataIn(string(ia), 200, 1), written, written), Manifest: true,
					Newest: on(20)}}),
			}
			out, rep := planOf(t, ReconcileRequest{Project: "p", At: day(2027, 3, 1), Listings: listings}, a, b)
			require.NoError(t, out.Validate())
			require.Len(t, rep.Changes, 1, "only A changes: %v", codesOf(rep))
			c := rep.Changes[0]
			assert.Equal(t, "A", c.UploadID)
			assert.Equal(t, ReconcileResized, c.Code, c.Detail)
			assert.Equal(t, [4]int64{300, 2, 100, 1}, [4]int64{c.FromBytes, c.FromObjects, c.ToBytes, c.ToObjects})
			assert.Equal(t, int64(200), c.DeletedBytes)
			assert.Positive(t, c.EarlyDeletion.ListCost, "booked as deleted, which errs high where A's entry counted it")
			assert.Contains(t, c.Detail, `upload "B" stores 1 objects (200 B) in its class inside its upload's root, which their entries count`)
			assert.Contains(t, c.Detail, "the cut by them is booked as deleted, with its early deletion, once, which errs high")
			for _, cl := range out.Entries[0].Closes {
				assert.False(t, cl.Duplicate, "no share of the cut is taken for a count that moved")
			}
		})
	}
}

// TestPlanReconcile_AMovedOuterUploadsCloseNamesItsNestedObjects pins the
// #2718 review's fourth finding, round 3: the move path, too, closes an
// outer entry that counted a nested upload's objects, and its reason names
// them, as the resize, gone and class closes do. "a", 2 GiB of GLACIER_IR
// at testLocation, counted a nested upload B's 1 GiB, which is all that is
// left under its root there; its upload is moved to movedTo. The close
// books the rest of its minimum on all of it, B's share too, once, which
// errs high.
func TestPlanReconcile_AMovedOuterUploadsCloseNamesItsNestedObjects(t *testing.T) {
	copied := reconcileAt.AddDate(0, 0, -30)
	there := dataIn("GLACIER_IR", gib, 1)
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, 2*gib, 2*gib, 2)
	listings := movedTo1979(there)
	listings[0].Nested = map[string][]ListedNested{"up-a": {{Upload: "B", Location: testLocation + "/uploads/up-a/nested",
		Class: "GLACIER_IR", Bytes: gib}}}
	listings[1].Uploads["up-a"] = ListedUpload{Data: datedAt(there, copied, copied), Manifest: true, Newest: copied}
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a)
	require.NoError(t, out.Validate())
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
	closed := rep.Changes[0]
	assert.Equal(t, "a", closed.EntryID)
	assert.Positive(t, closed.EarlyDeletion.ListCost, "the rest of a's minimum is booked, B's share with it")
	assert.Contains(t, closed.Detail, `upload "B" stores 1 objects (1073741824 B) in its class inside its upload's root, which their entries count`)
	assert.Contains(t, closed.Detail, "the cut by them is booked as deleted, with its early deletion, once, which errs high")
}
