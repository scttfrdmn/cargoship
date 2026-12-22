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
// review's second and third findings, as the ledger records them. Upload A
// is at s3://b/nest, and upload B is stored inside A's root, at
// nest/uploads/A/nested: B's chunk was written on 02-18, and B's entry
// recorded on 02-20. A's entry counts B's chunk, as a reconcile's
// correction of it measured it (300 B in 2 objects), and the listing of
// A's location now leaves B's chunk out (ListedUpload.Nested), as this
// build lists it.
//
//   - A reconcile that measured A while B was storing it, before B's entry
//     was recorded (02-19), counted it: the cut is reattributed, with no
//     early deletion.
//   - One that measured A after B's entry was recorded (02-25) may have
//     counted it, as a release before v0.55.0 did (the upgrade ledger), or
//     may not have, as this build doesn't. That isn't told apart, so the
//     cut is booked as deleted, with its early deletion, which errs high:
//     the reason says so, naming B.
//   - One before B's chunk was written (02-17) didn't count it: its cut is
//     booked as deleted, and the reason names B's chunk alike.
func TestPlanReconcile_AnOuterEntryThatCountedANestedUpload(t *testing.T) {
	const nest, nested = "s3://b/nest", "s3://b/nest/uploads/A/nested"
	ia := config.StorageClassStandardIA
	on := func(d int) time.Time { return day(2027, 2, d) }
	for _, tc := range []struct {
		name     string
		measured time.Time
		code     ReconcileCode
		deleted  int64
	}{
		{"measured while B was storing it", on(19), ReconcileReattributed, 0},
		{"measured after B's entry was recorded: the upgrade ledger", on(25), ReconcileResized, 200},
		{"measured before B's chunk was written", on(17), ReconcileResized, 200},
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
					Newest: on(15), Nested: []ListedNested{{Upload: "B", Location: nested, Class: string(ia), Bytes: 200, Written: written}}}}),
				listingAt(nested, map[string]ListedUpload{"B": {Data: datedAt(dataIn(string(ia), 200, 1), written, written), Manifest: true,
					Newest: on(20)}}),
			}
			out, rep := planOf(t, ReconcileRequest{Project: "p", At: day(2027, 3, 1), Listings: listings}, a, b)
			require.NoError(t, out.Validate())
			require.Len(t, rep.Changes, 1, "only A changes: %v", codesOf(rep))
			c := rep.Changes[0]
			assert.Equal(t, "A", c.UploadID)
			assert.Equal(t, tc.code, c.Code, c.Detail)
			assert.Equal(t, [4]int64{300, 2, 100, 1}, [4]int64{c.FromBytes, c.FromObjects, c.ToBytes, c.ToObjects})
			assert.Equal(t, tc.deleted, c.DeletedBytes)
			if tc.deleted == 0 {
				assert.Zero(t, c.EarlyDeletion.ListCost, "a count that moved books no early deletion")
				return
			}
			assert.Positive(t, c.EarlyDeletion.ListCost, "booked as deleted, which errs high")
			assert.Contains(t, c.Detail, `upload "B" stores 1 objects (200 B) in its class inside its upload's root, which their entries count`)
			assert.Contains(t, c.Detail, "as one before v0.55.0 did, the cut by them is booked as deleted, with its early deletion, which errs high")
		})
	}
}

// TestPlanReconcile_AReattributionNeedsAMarginOfClockSkew pins the #2718
// review's second finding, round 2. The rule compares three clocks: the
// nested object's LastModified (S3's), when the outer entry was measured
// (the budget store's), and when the nested upload's entry was recorded
// (its uploader's). With the nested uploader's clock 10 minutes fast, its
// entry looked recorded after a measurement that followed it, which
// measured none of its objects, so a deletion of the outer upload's own
// data was taken for a count that moved, and booked no early deletion:
// low. Each of the two must hold by reattributeMargin, or the cut is booked
// as deleted, with its early deletion, which errs high.
func TestPlanReconcile_AReattributionNeedsAMarginOfClockSkew(t *testing.T) {
	const nest, nested = "s3://b/nest", "s3://b/nest/uploads/A/nested"
	ia := config.StorageClassStandardIA
	measured := day(2027, 2, 19)
	for _, tc := range []struct {
		name              string
		written, recorded time.Duration // from the measurement
		code              ReconcileCode
	}{
		{"written and recorded outside the margin", -20 * time.Minute, 20 * time.Minute, ReconcileReattributed},
		{"written within it", -10 * time.Minute, 20 * time.Minute, ReconcileResized},
		{"recorded within it: the nested uploader's clock 10 minutes fast", -20 * time.Minute, 10 * time.Minute, ReconcileResized},
		{"both within it", -10 * time.Minute, 10 * time.Minute, ReconcileResized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testEntry("A", "p", ia, 100, 1, day(2027, 2, 15))
			a.UploadID, a.Location, a.StoredBytes, a.MinDays = "A", nest, 100, pricingfallback.MinStorageDays(ia)
			a.Closes = []AccrualClose{{ID: "measured", At: measured, RemainingBytes: 300, RemainingObjects: 2, Reason: CloseReconcile}}
			b := testEntry("B", "p", ia, 200, 1, measured.Add(tc.recorded))
			b.UploadID, b.Location, b.StoredBytes, b.MinDays = "B", nested, 200, pricingfallback.MinStorageDays(ia)
			written := measured.Add(tc.written)
			listings := []ReconcileListing{
				listingAt(nest, map[string]ListedUpload{"A": {Data: datedAt(dataIn(string(ia), 100, 1), day(2027, 2, 15), day(2027, 2, 15)),
					Manifest: true, Newest: day(2027, 2, 15),
					Nested: []ListedNested{{Upload: "B", Location: nested, Class: string(ia), Bytes: 200, Written: written}}}}),
				listingAt(nested, map[string]ListedUpload{"B": {Data: datedAt(dataIn(string(ia), 200, 1), written, written), Manifest: true,
					Newest: written}}),
			}
			out, rep := planOf(t, ReconcileRequest{Project: "p", At: day(2027, 3, 1), Listings: listings}, a, b)
			require.NoError(t, out.Validate())
			require.Len(t, rep.Changes, 1, "only A changes: %v", codesOf(rep))
			c := rep.Changes[0]
			assert.Equal(t, tc.code, c.Code, c.Detail)
			if tc.code == ReconcileReattributed {
				assert.Zero(t, c.DeletedBytes)
				assert.Zero(t, c.EarlyDeletion.ListCost, "a count that moved books no early deletion")
				return
			}
			assert.Equal(t, int64(200), c.DeletedBytes, "booked as deleted")
			assert.Positive(t, c.EarlyDeletion.ListCost, "with its early deletion, which errs high")
			assert.Contains(t, c.Detail, `upload "B" stores 1 objects (200 B) in its class inside its upload's root`)
		})
	}
}

// TestPlanReconcile_ARepricingMeasuresNoBytes pins the #2718 review's third
// finding, round 2. A reconcile re-prices an entry whose listing agrees with
// it, which measures none of its bytes: one after the nested upload's entry
// was recorded closed the window of the rule for good, and the next run
// booked the cut by the nested objects A's entry counted before as deleted
// (resized), with an early deletion that didn't happen. A re-pricing is no
// measurement: the correction before it is A's last.
func TestPlanReconcile_ARepricingMeasuresNoBytes(t *testing.T) {
	const nest, nested = "s3://b/nest", "s3://b/nest/uploads/A/nested"
	ia := config.StorageClassStandardIA
	on := func(d int) time.Time { return day(2027, 2, d) }
	a := testEntry("A", "p", ia, 100, 1, on(15))
	a.UploadID, a.Location, a.StoredBytes, a.MinDays = "A", nest, 100, pricingfallback.MinStorageDays(ia)
	a.Closes = []AccrualClose{{ID: "measured", At: on(19), RemainingBytes: 300, RemainingObjects: 2, Reason: CloseReconcile}}
	// Re-priced on 02-22, after B's entry was recorded on 02-20.
	a = repricedAt(a, on(22), scaledRate(a.Rate, 1, on(22)))
	b := testEntry("B", "p", ia, 200, 1, on(20))
	b.UploadID, b.Location, b.StoredBytes, b.MinDays = "B", nested, 200, pricingfallback.MinStorageDays(ia)
	written := on(18)
	listings := []ReconcileListing{
		listingAt(nest, map[string]ListedUpload{"A": {Data: datedAt(dataIn(string(ia), 100, 1), on(15), on(15)), Manifest: true,
			Newest: on(15), Nested: []ListedNested{{Upload: "B", Location: nested, Class: string(ia), Bytes: 200, Written: written}}}}),
		listingAt(nested, map[string]ListedUpload{"B": {Data: datedAt(dataIn(string(ia), 200, 1), written, written), Manifest: true,
			Newest: on(20)}}),
	}
	out, rep := planOf(t, ReconcileRequest{Project: "p", At: day(2027, 3, 1), Listings: listings}, a, b)
	require.NoError(t, out.Validate())
	require.Len(t, rep.Changes, 1, "only A changes: %v", codesOf(rep))
	c := rep.Changes[0]
	assert.Equal(t, ReconcileReattributed, c.Code, c.Detail)
	assert.Equal(t, [4]int64{300, 2, 100, 1}, [4]int64{c.FromBytes, c.FromObjects, c.ToBytes, c.ToObjects})
	assert.Zero(t, c.DeletedBytes)
	assert.Zero(t, c.EarlyDeletion.ListCost, "a count that moved books no early deletion")
}
