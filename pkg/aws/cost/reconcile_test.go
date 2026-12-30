package cost

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// reconcileAt is the tests' snapshot: within GLACIER_IR's 90-day minimum
// of an entry from 10 January, past STANDARD_IA's 30.
var reconcileAt = time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)

// recordedAt is when the tests' entries were recorded.
var recordedAt = day(2027, 1, 10)

const testLocation = "s3://b/p"

// locatedEntry is an open entry of upload "up-<id>" at testLocation, raw
// bytes stored as stored bytes (0: not measured) in objects objects, with
// its class's minimum.
func locatedEntry(id, project string, class config.StorageClass, raw, stored, objects int64) AccrualEntry {
	e := testEntry(id, project, class, raw, objects, recordedAt)
	e.UploadID, e.Location, e.StoredBytes = "up-"+id, testLocation, stored
	e.MinDays = pricingfallback.MinStorageDays(class)
	return e
}

// dataIn is a listed upload's data in one class.
func dataIn(class string, bytes, objects int64) map[string]ListedClass {
	return map[string]ListedClass{class: {Bytes: bytes, Objects: objects}}
}

// storedUpload is an upload with a final manifest and data, stored long
// before the snapshot: an hour after the tests' entries were recorded, so
// that where it was moved to, it was copied there then, not replicated
// (#1979 review, round 3).
func storedUpload(data map[string]ListedClass) ListedUpload {
	at := recordedAt.Add(time.Hour)
	return ListedUpload{Data: datedAt(data, at, at), Manifest: true, Newest: at}
}

// undated is data without the times its objects were written, to compare
// with dataIn.
func undated(data map[string]ListedClass) map[string]ListedClass {
	return datedAt(data, time.Time{}, time.Time{})
}

// datedAt is data with each class's objects written from first to last.
func datedAt(data map[string]ListedClass, first, last time.Time) map[string]ListedClass {
	out := make(map[string]ListedClass, len(data))
	for class, m := range data {
		m.Oldest, m.Newest = first, last
		out[class] = m
	}
	return out
}

// listingAt is a listing of loc.
func listingAt(loc string, uploads map[string]ListedUpload) ReconcileListing {
	return ReconcileListing{Location: loc, Region: "us-east-1", Uploads: uploads}
}

// testOpen prices an entry reconcile opens from the fallback table.
func testOpen(e *AccrualEntry) {
	accrualPricer{contract: pricelist.NewContract(nil)}.reconciled(e, premiums{}, reconcileAt)
}

// planOf plans req (at reconcileAt when it names no time) against entries.
func planOf(t *testing.T, req ReconcileRequest, entries ...AccrualEntry) (AccrualLedger, ReconcileReport) {
	t.Helper()
	if req.At.IsZero() {
		req.At = reconcileAt
	}
	out, rep, err := planReconcile(AccrualLedger{Entries: entries}, req, testOpen, nil)
	require.NoError(t, err)
	return out, rep
}

// codesOf is the codes of rep's changes, in order.
func codesOf(rep ReconcileReport) []ReconcileCode {
	var out []ReconcileCode
	for _, c := range rep.Changes {
		out = append(out, c.Code)
	}
	return out
}

// skipCodes is the codes of rep's skips, in order.
func skipCodes(rep ReconcileReport) []ReconcileCode {
	var out []ReconcileCode
	for _, s := range rep.Skipped {
		out = append(out, s.Code)
	}
	return out
}

// entryByID is out's entry id.
func entryByID(t *testing.T, out AccrualLedger, id string) AccrualEntry {
	t.Helper()
	for _, e := range out.Entries {
		if e.ID == id {
			return e
		}
	}
	require.Failf(t, "no entry", "%s", id)
	return AccrualEntry{}
}

// earlyDeletion is what deleting bytes as objects objects of e at at books
// for the rest of its minimum.
func earlyDeletion(e AccrualEntry, bytes, objects int64, at time.Time) pricelist.Amount {
	return e.monthly(bytes, objects).Times(storageMonths(at, e.minimumEnd()))
}

// TestPlanReconcile_Gone: an upload none of whose objects is stored is closed
// whole at the snapshot, which books the rest of its class's minimum, and
// the change says when the data was last seen (#1477).
func TestPlanReconcile_Gone(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 0, 10)
	out, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, nil)}}, e)
	require.Equal(t, []ReconcileCode{ReconcileGone}, codesOf(rep))
	c := rep.Changes[0]
	assert.Equal(t, recordedAt, c.SeenAt, "the record is the last that saw it")
	assert.Equal(t, 10*gib, c.FromBytes)
	want := earlyDeletion(e, 10*gib, 10, reconcileAt)
	assertAmount(t, want.ListCost, want.NetCost, c.EarlyDeletion, "the rest of the minimum")
	got := entryByID(t, out, e.ID)
	end, closed := got.ClosedAt()
	require.True(t, closed)
	assert.Equal(t, reconcileAt, end)
	require.Len(t, got.Closes, 1)
	assert.Equal(t, AccrualClose{ID: c.CloseID, At: reconcileAt, Whole: true, Reason: CloseReconcile}, got.Closes[0])
}

// TestPlanReconcile_MatchesALocationInOneForm: an entry's location and a
// listing's are compared in UploadLocation's form, never as spelled. An
// entry whose location is spelled another way (a hand-edited ledger) is
// still its upload's: it isn't closed as gone, and its data isn't reported
// untracked (#1477, the #1867 review).
func TestPlanReconcile_MatchesALocationInOneForm(t *testing.T) {
	for _, spelled := range []string{testLocation, "s3://b/p/", "s3://b//p", "s3://b///p///"} {
		for _, listed := range []string{testLocation, "s3://b/p/", "s3://b//p"} {
			e := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 2)
			e.Location = spelled
			_, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{listingAt(listed, map[string]ListedUpload{
				e.UploadID: storedUpload(dataIn("STANDARD", gib, 2)),
			})}}, e)
			assert.Empty(t, rep.Changes, "%q listed as %q", spelled, listed)
			assert.Empty(t, rep.Untracked, "%q listed as %q", spelled, listed)
			assert.Equal(t, 1, rep.Unchanged, "%q listed as %q", spelled, listed)
			assert.Equal(t, []ReconcileListed{{Location: testLocation, Uploads: 1}}, rep.Listed, "named in one form")
		}
	}
}

// TestPlanReconcile_LastSeenIsTheLastListing: a whole close's change dates the
// data's last sighting at the latest correction's listing, not its record.
func TestPlanReconcile_LastSeenIsTheLastListing(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassStandard, 10*gib, 10*gib, 10)
	seen := day(2027, 2, 1)
	e.Closes = []AccrualClose{{ID: "c", At: seen, RemainingBytes: 9 * gib, RemainingObjects: 9, Reason: CloseReconcile}}
	_, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, nil)}}, e)
	require.Equal(t, []ReconcileCode{ReconcileGone}, codesOf(rep))
	assert.Equal(t, seen, rep.Changes[0].SeenAt)
	assert.Equal(t, int64(9*gib), rep.Changes[0].FromBytes, "what the correction left")
}

// TestPlanReconcile_ManifestOnly: an upload whose manifest is stored with no
// data object under its roots isn't closed. A direct upload before v0.31.0
// stored its files outside uploads/<id>/, where they may be still.
func TestPlanReconcile_ManifestOnly(t *testing.T) {
	for name, u := range map[string]ListedUpload{
		"a final manifest":   {Manifest: true, Newest: recordedAt},
		"a partial manifest": {Other: 1, Newest: recordedAt},
	} {
		t.Run(name, func(t *testing.T) {
			e := locatedEntry("a", "p", config.StorageClassStandard, gib, 0, 1)
			out, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-a": u})}}, e)
			assert.Empty(t, rep.Changes)
			assert.Equal(t, []ReconcileCode{ReconcileManifestOnly}, skipCodes(rep))
			assert.Empty(t, entryByID(t, out, e.ID).Closes)
		})
	}
}

// TestPlanReconcile_BucketNotFound: S3 answering NoSuchBucket closes nothing
// on its own, since a wrong endpoint answers it for a bucket that exists:
// the entries are left open, and counted unreconciled, unless the user names
// the bucket gone.
func TestPlanReconcile_BucketNotFound(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, 0, 1)
	missing := ReconcileListing{Location: testLocation, BucketMissing: true}

	out, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{missing}}, e)
	assert.Empty(t, rep.Changes)
	assert.Equal(t, []ReconcileCode{ReconcileBucketNotFound}, skipCodes(rep))
	assert.Equal(t, 1, rep.Unreconciled)
	assert.Empty(t, entryByID(t, out, e.ID).Closes)

	out, rep = planOf(t, ReconcileRequest{Listings: []ReconcileListing{missing}, BucketsGone: []string{"b"}}, e)
	assert.Equal(t, []ReconcileCode{ReconcileBucketGone}, codesOf(rep))
	assert.Zero(t, rep.Unreconciled)
	got := entryByID(t, out, e.ID)
	_, closed := got.ClosedAt()
	assert.True(t, closed)
}

// TestPlanReconcile_RefusesABucketNamedGoneWrongly: a bucket named gone must
// be one listed that S3 said doesn't exist.
func TestPlanReconcile_RefusesABucketNamedGoneWrongly(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassStandard, gib, 0, 1)
	for name, tc := range map[string]struct {
		listing ReconcileListing
		want    string
	}{
		"a bucket S3 listed": {listingAt(testLocation, nil), "but S3 listed it"},
		"a bucket not listed": {
			ReconcileListing{Location: "s3://other", BucketMissing: true}, "no location listed is in it"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := planReconcile(AccrualLedger{Entries: []AccrualEntry{e}},
				ReconcileRequest{At: reconcileAt, Listings: []ReconcileListing{tc.listing}, BucketsGone: []string{"b"}}, testOpen, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestPlanReconcile_ClassTransition: an upload now stored in another class
// (a lifecycle rule) closes its entry in the old class, which books the rest
// of that class's minimum, as S3 bills a transition, and opens a reconcile
// entry in the new class at the snapshot, priced now, with no requests.
func TestPlanReconcile_ClassTransition(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 6*gib, 6)
	listed := storedUpload(dataIn("DEEP_ARCHIVE", 6*gib, 6))
	out, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-a": listed})}}, e)
	require.Equal(t, []ReconcileCode{ReconcileClassClosed, ReconcileClassOpened}, codesOf(rep))
	closed := rep.Changes[0]
	want := earlyDeletion(e, 6*gib, 6, reconcileAt)
	assertAmount(t, want.ListCost, want.NetCost, closed.EarlyDeletion, "GLACIER_IR's minimum")

	opened := rep.Changes[1]
	n := entryByID(t, out, opened.EntryID)
	assert.Equal(t, AccrualEntry{
		ID: opened.EntryID, Project: "p", UploadID: "up-a", Location: testLocation,
		Class: config.StorageClassDeepArchive, Region: "us-east-1", StoredBytes: 6 * gib, Objects: 6,
		Rate: n.Rate, MinDays: 180, Start: reconcileAt, AccrueFrom: reconcileAt, Origin: AccrualReconciled,
	}, n)
	assert.Equal(t, RateTable, n.Rate.Source, "the table, dated")
	assert.Equal(t, pricingfallback.VerifiedOn, n.Rate.VerifiedOn)
	assert.InDelta(t, pricingfallback.StoragePrice(config.StorageClassDeepArchive), n.Rate.List, 1e-12)
	require.NotNil(t, opened.Rate)
	assert.Equal(t, n.Rate, *opened.Rate)
}

// TestPlanReconcile_PartlyTransitioned: some of an upload's data moved to
// another class: its entry is corrected to what is left in its class, the
// part that moved booked as deleted from it, and the moved part is opened
// in its new class.
func TestPlanReconcile_PartlyTransitioned(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassStandardIA, 4*gib, 4*gib, 4)
	e.Start, e.AccrueFrom = day(2027, 2, 20), day(2027, 2, 20) // within its 30 days
	listed := storedUpload(map[string]ListedClass{"STANDARD_IA": {Bytes: gib, Objects: 1}, "GLACIER": {Bytes: 3 * gib, Objects: 3}})
	out, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-a": listed})}}, e)
	require.Equal(t, []ReconcileCode{ReconcileResized, ReconcileClassOpened}, codesOf(rep))
	r := rep.Changes[0]
	assert.Equal(t, int64(3*gib), r.DeletedBytes)
	assert.Equal(t, int64(3), r.DeletedObjects)
	want := earlyDeletion(e, 3*gib, 3, reconcileAt)
	assertAmount(t, want.ListCost, want.NetCost, r.EarlyDeletion, "the part that left STANDARD_IA within its minimum")
	left := entryByID(t, out, e.ID)
	bytes, objects, open := left.openSize()
	assert.True(t, open)
	assert.Equal(t, [2]int64{gib, 1}, [2]int64{bytes, objects})
	assert.Equal(t, config.StorageClassGlacier, entryByID(t, out, rep.Changes[1].EntryID).Class)
}

// TestPlanReconcile_Resize: an entry whose upload stores another size in its
// class is corrected to it at the snapshot. A measured entry's shrink is
// booked as deleted; a raw-basis entry's isn't, its bytes being raw, unless
// its object count fell; a rise is a correction.
func TestPlanReconcile_Resize(t *testing.T) {
	ir := config.StorageClassGlacierIR
	for name, tc := range map[string]struct {
		entry                AccrualEntry
		listed               ListedClass
		deleted              [2]int64 // bytes, objects
		closedBytes, closedN int64    // what the close takes from the entry, for its charge
		detail               string
	}{
		"a raw-basis entry is measured": {
			entry: locatedEntry("a", "p", ir, 10*gib, 0, 10), listed: ListedClass{Bytes: 6 * gib, Objects: 10},
			detail: "measured: it was priced on its raw size (its past stays as recorded)",
		},
		"a raw-basis entry with no object count": {
			entry: locatedEntry("a", "p", ir, 10*gib, 0, 0), listed: ListedClass{Bytes: 6 * gib, Objects: 10},
			detail: "measured: it was priced on its raw size (its past stays as recorded)",
		},
		"a measured entry's shrink is deleted": {
			entry: locatedEntry("a", "p", ir, 10*gib, 8*gib, 8), listed: ListedClass{Bytes: 6 * gib, Objects: 6},
			deleted: [2]int64{2 * gib, 2}, closedBytes: 2 * gib, closedN: 2,
			detail: "corrected to the size listed",
		},
		"a raw-basis entry's fall in objects is deleted, at the average size left": {
			entry: locatedEntry("a", "p", ir, 10*gib, 0, 10), listed: ListedClass{Bytes: 3 * gib, Objects: 6},
			deleted: [2]int64{2 * gib, 4}, closedBytes: 4 * gib, closedN: 4,
			detail: "measured: it was priced on its raw size (its past stays as recorded)",
		},
		"a measured entry's rise": {
			entry: locatedEntry("a", "p", ir, 10*gib, 6*gib, 6), listed: ListedClass{Bytes: 7 * gib, Objects: 7},
			detail: "corrected to the size listed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := tc.entry
			listed := storedUpload(map[string]ListedClass{"GLACIER_IR": tc.listed})
			out, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-a": listed})}}, e)
			require.Equal(t, []ReconcileCode{ReconcileResized}, codesOf(rep))
			c := rep.Changes[0]
			assert.Equal(t, tc.deleted, [2]int64{c.DeletedBytes, c.DeletedObjects})
			assert.Equal(t, tc.detail, c.Detail)
			if tc.closedBytes > 0 {
				want := earlyDeletion(e, tc.closedBytes, tc.closedN, reconcileAt)
				assertAmount(t, want.ListCost, want.NetCost, c.EarlyDeletion, "the deleted part's minimum")
			} else {
				assert.Zero(t, c.EarlyDeletion, "nothing deleted, nothing charged")
			}
			got := entryByID(t, out, e.ID)
			bytes, objects, open := got.openSize()
			require.True(t, open)
			assert.Equal(t, [2]int64{tc.listed.Bytes, tc.listed.Objects}, [2]int64{bytes, objects}, "accrues on what is listed from the snapshot")
			assert.True(t, got.measured())
			assertSameCost(t, e.Cost(recordedAt, reconcileAt), got.Cost(recordedAt, reconcileAt), "the past is as recorded")
		})
	}
}

// TestPlanReconcile_RawEntryOfEmptyObjects: a raw-basis entry whose upload
// lists only empty objects in its class is left as it is: a correction to 0
// bytes with nothing deleted can't say so.
func TestPlanReconcile_RawEntryOfEmptyObjects(t *testing.T) {
	e := locatedEntry("a", "p", config.StorageClassStandard, gib, 0, 0)
	listed := storedUpload(dataIn("STANDARD", 0, 3))
	_, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-a": listed})}}, e)
	assert.Empty(t, rep.Changes)
	assert.Equal(t, []ReconcileCode{ReconcileEmptyObjects}, skipCodes(rep))
}

// TestPlanReconcile_LeavesRecentUploads: an upload recorded, or an entry of
// it closed, within the minimum age of the snapshot is left for a later run:
// the listing may have missed what it stored.
func TestPlanReconcile_LeavesRecentUploads(t *testing.T) {
	recent := locatedEntry("a", "p", config.StorageClassStandard, gib, 0, 1)
	recent.Start, recent.AccrueFrom = reconcileAt.Add(-time.Minute), reconcileAt.Add(-time.Minute)
	closedLately := locatedEntry("b", "p", config.StorageClassStandard, gib, 0, 1)
	sibling := locatedEntry("c", "p", config.StorageClassGlacier, gib, 0, 1)
	sibling.UploadID = closedLately.UploadID
	sibling.Closes = []AccrualClose{{ID: "d", At: reconcileAt.Add(-time.Minute), Whole: true, Reason: CloseDelete}}
	_, rep := planOf(t, ReconcileRequest{MinAge: DefaultReconcileMinAge, Listings: []ReconcileListing{listingAt(testLocation, nil)}},
		recent, closedLately, sibling)
	assert.Empty(t, rep.Changes)
	assert.Equal(t, []ReconcileCode{ReconcileRecent, ReconcileRecent}, skipCodes(rep))
}

// TestPlanReconcile_NoLocation: an entry with no location, of an upload no
// other entry of which is located, is matched by its upload ID under the
// locations given, and given the one it is found under; it is never closed
// as gone, since it may be stored anywhere. (One whose upload's other
// entries are located: reconcile_unlocated_test.go, #1926.)
func TestPlanReconcile_NoLocation(t *testing.T) {
	unlocated := func(id string) AccrualEntry {
		e := locatedEntry(id, "p", config.StorageClassStandard, gib, gib, 1)
		e.Location = ""
		return e
	}
	other := "s3://b/q"
	found := map[string]ListedUpload{"up-a": storedUpload(dataIn("STANDARD", gib, 1))}

	t.Run("found under one", func(t *testing.T) {
		out, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, found), listingAt(other, nil)},
			Given: []string{testLocation + "/", other}}, unlocated("a"))
		assert.Equal(t, []ReconcileCode{ReconcileLocated}, codesOf(rep))
		assert.Equal(t, 1, rep.Unchanged)
		assert.Equal(t, testLocation, entryByID(t, out, unlocated("a").ID).Location)
	})
	t.Run("found under none", func(t *testing.T) {
		out, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{listingAt(other, nil)}, Given: []string{other}}, unlocated("a"))
		assert.Empty(t, rep.Changes, "not closed")
		assert.Equal(t, []ReconcileCode{ReconcileNotFound}, skipCodes(rep))
		assert.Empty(t, entryByID(t, out, unlocated("a").ID).Closes)
	})
	t.Run("found under two", func(t *testing.T) {
		_, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, found), listingAt(other, found)},
			Given: []string{testLocation, other}}, unlocated("a"))
		assert.Empty(t, rep.Changes)
		assert.Equal(t, []ReconcileCode{ReconcileAmbiguous}, skipCodes(rep))
		// It may stand for one copy, but not for both (#1969 review, round
		// 4): each is reported, naming it.
		require.Len(t, rep.Untracked, 2)
		for _, x := range rep.Untracked {
			assert.Equal(t, ReconcileUntracked, x.Code)
			assert.Contains(t, x.Reason, `entry "a" (project "p", with no location, matched to no one location) may stand for part of it`)
		}
	})
	t.Run("no location given", func(t *testing.T) {
		_, rep := planOf(t, ReconcileRequest{}, unlocated("a"))
		assert.Empty(t, rep.Changes)
		assert.Equal(t, 1, rep.Unlocated)
	})
}

// TestPlanReconcile_ClosesAGoneUploadInTwoProjects: an upload whose open
// entries are in two projects is closed once none of it is stored, or its
// bucket is confirmed gone: each entry is closed whole, whichever stands for
// what. It used to be left as mixed_projects, and accrue for ever (#1913
// review). With a project, only its entries are closed.
func TestPlanReconcile_ClosesAGoneUploadInTwoProjects(t *testing.T) {
	entries := func() []AccrualEntry {
		a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
		b := locatedEntry("b", "q", config.StorageClassGlacier, gib, gib, 1)
		b.UploadID = a.UploadID
		return []AccrualEntry{a, b}
	}
	gone := []ReconcileListing{listingAt(testLocation, nil)}
	bucketGone := []ReconcileListing{{Location: testLocation, Region: "us-east-1", BucketMissing: true}}
	manifestOnly := []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-a": {Manifest: true, Newest: recordedAt}})}
	for _, tc := range []struct {
		name string
		req  ReconcileRequest
		code ReconcileCode
		// closed and skipped are the entries closed and left with code.
		closed, skipped []string
	}{
		{"gone", ReconcileRequest{Listings: gone}, ReconcileGone, []string{"a", "b"}, nil},
		{"gone, one project's", ReconcileRequest{Listings: gone, Project: "q"}, ReconcileGone, []string{"b"}, nil},
		{"its bucket gone", ReconcileRequest{Listings: bucketGone, BucketsGone: []string{"b"}}, ReconcileBucketGone, []string{"a", "b"}, nil},
		{"its bucket gone, one project's", ReconcileRequest{Listings: bucketGone, BucketsGone: []string{"b"}, Project: "q"}, ReconcileBucketGone, []string{"b"}, nil},
		{"its bucket not found", ReconcileRequest{Listings: bucketGone}, ReconcileBucketNotFound, nil, []string{"a", "b"}},
		{"its bucket not found, one project's", ReconcileRequest{Listings: bucketGone, Project: "q"}, ReconcileBucketNotFound, nil, []string{"b"}},
		{"only its manifest", ReconcileRequest{Listings: manifestOnly}, ReconcileManifestOnly, nil, []string{"a", "b"}},
		{"only its manifest, one project's", ReconcileRequest{Listings: manifestOnly, Project: "q"}, ReconcileManifestOnly, nil, []string{"b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, rep := planOf(t, tc.req, entries()...)
			var closed, skipped []string
			for _, c := range rep.Changes {
				assert.Equal(t, tc.code, c.Code)
				closed = append(closed, c.EntryID)
			}
			for _, s := range rep.Skipped {
				assert.Equal(t, tc.code, s.Code)
				skipped = append(skipped, s.EntryID)
			}
			assert.Equal(t, tc.closed, closed, "closed")
			assert.Equal(t, tc.skipped, skipped, "skipped")
			if tc.code == ReconcileBucketNotFound {
				assert.Equal(t, len(tc.skipped), rep.Unreconciled, "unreconciled")
			} else {
				assert.Zero(t, rep.Unreconciled, "unreconciled")
			}
			for _, e := range entries() {
				assert.Equal(t, !slices.Contains(tc.closed, e.ID), isOpen(t, out, e.ID), e.ID)
			}
		})
	}
}

// TestPlanReconcile_UploadsItCantSplit: an upload whose open entries are in
// two projects, or two in one class, is left as it is.
func TestPlanReconcile_UploadsItCantSplit(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	b := locatedEntry("b", "q", config.StorageClassGlacier, gib, gib, 1)
	b.UploadID = a.UploadID
	listing := []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-a": storedUpload(dataIn("DEEP_ARCHIVE", gib, 1))})}
	_, rep := planOf(t, ReconcileRequest{Listings: listing}, a, b)
	assert.Empty(t, rep.Changes)
	assert.Equal(t, []ReconcileCode{ReconcileMixedProjects, ReconcileMixedProjects}, skipCodes(rep))

	// An entry with no location that a --location finds by its upload ID is
	// given it before the upload is left as mixed_projects: where it is
	// stored doesn't depend on whose the data is, and later runs then check
	// it unasked (#1913 review, round 3).
	unlocated := a
	unlocated.Location = ""
	out, rep := planOf(t, ReconcileRequest{Listings: listing, Given: []string{testLocation}}, unlocated, b)
	require.Equal(t, []ReconcileCode{ReconcileLocated}, codesOf(rep))
	assert.Equal(t, unlocated.ID, rep.Changes[0].EntryID)
	assert.Equal(t, []ReconcileCode{ReconcileMixedProjects, ReconcileMixedProjects}, skipCodes(rep))
	assert.Equal(t, testLocation, entryByID(t, out, unlocated.ID).Location)
	assert.True(t, isOpen(t, out, unlocated.ID))
	assert.True(t, isOpen(t, out, b.ID))

	b.Project, b.Class = "p", config.StorageClassStandard
	_, rep = planOf(t, ReconcileRequest{Listings: listing}, a, b)
	assert.Equal(t, []ReconcileCode{ReconcileClassOpened}, codesOf(rep), "the class no entry has")
	assert.Equal(t, []ReconcileCode{ReconcileSharedClass, ReconcileSharedClass}, skipCodes(rep))
}

// TestPlanReconcile_Untracked: data no open entry stands for is reported;
// --adopt opens it in the project named, only once its upload has a final
// manifest and was stored before the minimum age (P9). A run without
// --adopt reports it as the run with --adopt does, so it names --adopt only
// for data that run adopts (#1979 review, round 5). It is adopted from its
// earliest object's LastModified, when the first of it was stored, as no
// entry of its upload counted it before (#3011).
func TestPlanReconcile_Untracked(t *testing.T) {
	uploads := map[string]ListedUpload{
		"up-done":    storedUpload(dataIn("STANDARD", gib, 2)),
		"up-running": {Data: dataIn("STANDARD", gib, 1), Other: 1, Newest: recordedAt},
		"up-fresh":   {Data: dataIn("STANDARD", gib, 1), Manifest: true, Newest: reconcileAt.Add(-time.Minute)},
	}
	listing := []ReconcileListing{listingAt(testLocation, uploads)}

	_, rep := planOf(t, ReconcileRequest{MinAge: DefaultReconcileMinAge, Listings: listing})
	assert.Empty(t, rep.Changes)
	require.Len(t, rep.Untracked, 3)
	codes := map[string]ReconcileCode{}
	for _, u := range rep.Untracked {
		codes[u.UploadID] = u.Code
		if u.Code != ReconcileUntracked {
			assert.NotContains(t, u.Reason, "--adopt", u.UploadID)
		}
	}
	assert.Equal(t, map[string]ReconcileCode{"up-done": ReconcileUntracked, "up-running": ReconcileNoFinalManifest, "up-fresh": ReconcileRecent}, codes)

	out, rep := planOf(t, ReconcileRequest{MinAge: DefaultReconcileMinAge, Listings: listing, Project: "p", Adopt: true})
	require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep))
	n := entryByID(t, out, rep.Changes[0].EntryID)
	assert.Equal(t, [5]string{"p", "up-done", testLocation, "STANDARD", string(AccrualReconciled)},
		[5]string{n.Project, n.UploadID, n.Location, string(n.Class), string(n.Origin)})
	stored := recordedAt.Add(time.Hour) // storedUpload's
	assert.Equal(t, stored, n.Start, "from its earliest object's LastModified")
	assert.Equal(t, stored, rep.Changes[0].At)
	assert.Contains(t, rep.Changes[0].Detail, "from its earliest object's LastModified, "+stored.Format(time.RFC3339))
	codes = map[string]ReconcileCode{}
	for _, u := range rep.Untracked {
		codes[u.UploadID] = u.Code
	}
	assert.Equal(t, map[string]ReconcileCode{"up-running": ReconcileNoFinalManifest, "up-fresh": ReconcileRecent}, codes)

	_, _, err := planReconcile(AccrualLedger{}, ReconcileRequest{At: reconcileAt, Adopt: true}, testOpen, nil)
	assert.ErrorContains(t, err, "needs the project")
}

// TestPlanReconcile_DoesntAdoptWhatClosedRecently: an upload whose entries
// were all closed within --min-age of the snapshot (or after it, by another
// writer's clock) isn't adopted: the listing may predate the delete that
// closed it, and adopting it would open a second entry and book its whole
// minimum again. It is reported as recent (#1892 review, I1).
func TestPlanReconcile_DoesntAdoptWhatClosedRecently(t *testing.T) {
	for name, closedAt := range map[string]time.Time{
		"after the snapshot":      reconcileAt.Add(time.Minute),
		"within --min-age":        reconcileAt.Add(-5 * time.Minute),
		"at the --min-age cutoff": reconcileAt.Add(-DefaultReconcileMinAge),
	} {
		t.Run(name, func(t *testing.T) {
			e := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
			e.Closes = []AccrualClose{{ID: "del", At: closedAt, Whole: true, Reason: CloseDelete}}
			listing := []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{
				e.UploadID: storedUpload(dataIn("GLACIER_IR", gib, 1)),
			})}
			out, rep := planOf(t, ReconcileRequest{MinAge: DefaultReconcileMinAge, Listings: listing, Project: "p", Adopt: true}, e)
			assert.Empty(t, rep.Changes, "nothing adopted")
			assert.Len(t, out.Entries, 1)
			require.Len(t, rep.Untracked, 1)
			assert.Equal(t, ReconcileRecent, rep.Untracked[0].Code)
			assert.Equal(t, e.UploadID, rep.Untracked[0].UploadID)
		})
	}

	// Closed before --min-age, its data is untracked, and adopted.
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	e.Closes = []AccrualClose{{ID: "del", At: reconcileAt.Add(-time.Hour), Whole: true, Reason: CloseDelete}}
	listing := []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{e.UploadID: storedUpload(dataIn("GLACIER_IR", gib, 1))})}
	_, rep := planOf(t, ReconcileRequest{MinAge: DefaultReconcileMinAge, Listings: listing, Project: "p", Adopt: true}, e)
	assert.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep))
}

// TestPlanReconcile_DoesntAdoptWhatClosedRecentlyElsewhere (#1903 N1): an
// entry of the upload closed, whole or in part, within --min-age, or closed
// and recorded within it, keeps its data from being adopted whatever its
// location: also when it has none, or another, and isn't grouped under the
// location listed. The listing may predate the delete, prune or scuttle that
// closed it, and that entry may be the one that stood for this data. Closed
// before --min-age, it is adopted.
func TestPlanReconcile_DoesntAdoptWhatClosedRecentlyElsewhere(t *testing.T) {
	within, before := reconcileAt.Add(-time.Minute), reconcileAt.Add(-time.Hour)
	whole := func(at time.Time) AccrualClose {
		return AccrualClose{ID: "del", At: at, Whole: true, Reason: CloseDelete}
	}
	for _, tc := range []struct {
		name     string
		location string
		close    AccrualClose
		adopted  bool
	}{
		{"no location, closed within --min-age", "", whole(within), false},
		{"another location, closed within --min-age", "s3://other/p", whole(within), false},
		{"a bad location, closed within --min-age", "other/p", whole(within), false},
		{"another location, partly closed within --min-age", "s3://other/p",
			AccrualClose{ID: "prune", At: within, RemainingBytes: gib / 2, RemainingObjects: 1, Reason: ClosePrune}, false},
		// Recorded within --min-age, and closed by a writer whose clock was
		// behind: closed at its start, which is recent.
		{"no location, recorded within --min-age, closed before it", "", whole(before.Add(-time.Hour)), false},
		{"no location, closed before --min-age", "", whole(before), true},
		{"another location, closed before --min-age", "s3://other/p", whole(before), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
			e.Location, e.Closes = tc.location, []AccrualClose{tc.close}
			if tc.close.At.Before(before) {
				e.Start, e.AccrueFrom = within, within
			}
			// Another open entry's location is listed, without --location, and
			// up-a's data is under it.
			other := locatedEntry("b", "p", config.StorageClassStandard, gib, gib, 1)
			listing := []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{
				e.UploadID:     storedUpload(dataIn("GLACIER_IR", gib, 1)),
				other.UploadID: storedUpload(dataIn("STANDARD", gib, 1)),
			})}
			out, rep := planOf(t, ReconcileRequest{MinAge: DefaultReconcileMinAge, Listings: listing, Project: "p", Adopt: true}, e, other)
			if tc.adopted {
				assert.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep), "closed long ago, its data is adopted")
				return
			}
			assert.Empty(t, rep.Changes, "nothing adopted")
			assert.Len(t, out.Entries, 2)
			require.Len(t, rep.Untracked, 1)
			assert.Equal(t, e.UploadID, rep.Untracked[0].UploadID)
			if _, closed := e.ClosedAt(); !closed && tc.location != "" {
				// Still open under a location the run doesn't list: that
				// refusal, which no wait clears, is reported first (#2053
				// review).
				assert.Equal(t, ReconcileUntracked, rep.Untracked[0].Code)
				assert.Contains(t, rep.Untracked[0].Reason, `its upload has an open entry under "`+tc.location+`", which this run doesn't list`)
				return
			}
			assert.Equal(t, ReconcileRecent, rep.Untracked[0].Code)
		})
	}
}

// TestPlanReconcile_ProjectScope: with a project, only its entries change,
// and another project's upload isn't untracked.
func TestPlanReconcile_ProjectScope(t *testing.T) {
	mine := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	theirs := locatedEntry("b", "q", config.StorageClassStandard, gib, gib, 1)
	// theirs is listed at another size, so judging it would resize it.
	listing := []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-b": storedUpload(dataIn("STANDARD", 2*gib, 2))})}
	out, rep := planOf(t, ReconcileRequest{Project: "p", Listings: listing}, mine, theirs)
	assert.Equal(t, []ReconcileCode{ReconcileGone}, codesOf(rep))
	assert.Equal(t, mine.ID, rep.Changes[0].EntryID)
	assert.Empty(t, rep.Untracked)
	assert.Empty(t, entryByID(t, out, theirs.ID).Closes)
}

// TestPlanReconcile_SkipsWhatItCantList: a carried entry stands for trimmed
// records, not an upload; an entry whose location isn't an s3:// one is
// reported.
func TestPlanReconcile_SkipsWhatItCantList(t *testing.T) {
	carried := locatedEntry("a", "p", config.StorageClassStandard, gib, 0, 0)
	carried.Origin, carried.UploadID, carried.Location = AccrualCarried, CarriedForwardKey, ""
	bad := locatedEntry("b", "p", config.StorageClassStandard, gib, 0, 0)
	bad.Location = "b/p"
	_, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, nil)}}, carried, bad)
	assert.Empty(t, rep.Changes)
	assert.Equal(t, []ReconcileCode{ReconcileBadLocation}, skipCodes(rep))
	assert.Zero(t, rep.Unlocated, "a carried entry has no location to give")
}

// TestPlanReconcile_IsIdempotent: a second run that lists what the first one
// wrote changes nothing.
func TestPlanReconcile_IsIdempotent(t *testing.T) {
	entries := []AccrualEntry{
		locatedEntry("gone", "p", config.StorageClassGlacierIR, gib, 0, 1),
		locatedEntry("moved", "p", config.StorageClassStandardIA, gib, gib, 1),
		locatedEntry("raw", "p", config.StorageClassStandard, 10*gib, 0, 10),
		locatedEntry("same", "p", config.StorageClassStandard, gib, gib, 1),
	}
	uploads := map[string]ListedUpload{
		"up-moved": storedUpload(dataIn("GLACIER", gib, 1)),
		"up-raw":   storedUpload(dataIn("STANDARD", 6*gib, 10)),
		"up-same":  storedUpload(dataIn("STANDARD", gib, 1)),
		"up-new":   storedUpload(dataIn("STANDARD", gib, 1)),
	}
	req := ReconcileRequest{MinAge: DefaultReconcileMinAge, Listings: []ReconcileListing{listingAt(testLocation, uploads)}, Project: "p", Adopt: true}
	out, rep := planOf(t, req, entries...)
	assert.ElementsMatch(t, []ReconcileCode{ReconcileGone, ReconcileClassClosed, ReconcileClassOpened, ReconcileResized, ReconcileAdopted}, codesOf(rep))
	assert.Equal(t, 1, rep.Unchanged)

	req.At = reconcileAt.Add(time.Hour)
	again, rep, err := planReconcile(out, req, testOpen, nil)
	require.NoError(t, err)
	assert.Empty(t, rep.Changes)
	assert.Empty(t, rep.Skipped)
	assert.Empty(t, rep.Untracked)
	assert.Equal(t, 4, rep.Unchanged, "same, raw, and the two it opened")
	assert.Equal(t, out, again)
}

// TestReconcileCodes_AreStable: the codes --json gives scripts are a
// contract.
func TestReconcileCodes_AreStable(t *testing.T) {
	assert.Equal(t, map[ReconcileCode]string{
		ReconcileGone: "gone", ReconcileBucketGone: "bucket_gone", ReconcileClassClosed: "class_closed",
		ReconcileClassOpened: "class_opened", ReconcileResized: "resized", ReconcileLocated: "located",
		ReconcileAdopted: "adopted", ReconcileBucketNotFound: "bucket_not_found", ReconcileRecent: "recent",
		ReconcileManifestOnly: "manifest_only", ReconcileNotFound: "not_found", ReconcileAmbiguous: "ambiguous", ReconcileMoved: "moved",
		ReconcileMixedProjects: "mixed_projects", ReconcileSharedClass: "shared_class", ReconcileEmptyObjects: "empty_objects",
		ReconcileBadLocation: "bad_location", ReconcileUntracked: "untracked", ReconcileNoFinalManifest: "no_final_manifest",
		ReconcileCountedTwice: "counted_twice",
	}, map[ReconcileCode]string{
		ReconcileGone: string(ReconcileGone), ReconcileBucketGone: string(ReconcileBucketGone), ReconcileClassClosed: string(ReconcileClassClosed),
		ReconcileClassOpened: string(ReconcileClassOpened), ReconcileResized: string(ReconcileResized), ReconcileLocated: string(ReconcileLocated),
		ReconcileAdopted: string(ReconcileAdopted), ReconcileBucketNotFound: string(ReconcileBucketNotFound), ReconcileRecent: string(ReconcileRecent),
		ReconcileManifestOnly: string(ReconcileManifestOnly), ReconcileNotFound: string(ReconcileNotFound), ReconcileAmbiguous: string(ReconcileAmbiguous), ReconcileMoved: string(ReconcileMoved),
		ReconcileMixedProjects: string(ReconcileMixedProjects), ReconcileSharedClass: string(ReconcileSharedClass), ReconcileEmptyObjects: string(ReconcileEmptyObjects),
		ReconcileBadLocation: string(ReconcileBadLocation), ReconcileUntracked: string(ReconcileUntracked), ReconcileNoFinalManifest: string(ReconcileNoFinalManifest),
		ReconcileCountedTwice: string(ReconcileCountedTwice),
	})
}
