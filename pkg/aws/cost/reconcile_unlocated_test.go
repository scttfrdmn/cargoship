package cost

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #1926: an entry with no location (one adopted from a release before
// v0.52.0) is grouped with the entries of its upload that have one, by its
// upload ID, before reconcile decides anything by class, as a deletion
// groups them (#1913). Left out, it stayed open beside the class_opened
// entry its located sibling's group opened for the same data, which then
// accrued twice.

// siblingOf is an open entry of upload "up-a" with no location, in class and
// project, of 1 GiB in 1 object, measured.
func siblingOf(id, project string, class config.StorageClass) AccrualEntry {
	e := locatedEntry(id, project, class, gib, gib, 1)
	e.UploadID, e.Location = "up-a", ""
	return e
}

// glacierListing is a listing of loc holding upload "up-a", 1 GiB in 1
// object in GLACIER.
func glacierListing(loc string) ReconcileListing {
	return listingAt(loc, map[string]ListedUpload{"up-a": storedUpload(dataIn("GLACIER", gib, 1))})
}

// TestPlanReconcile_GroupsAnUnlocatedEntryWithItsUploadsLocatedOnes: with no
// --location, the unlocated GLACIER entry of an upload whose STANDARD entry
// is located is grouped with it. The listing finds the upload in GLACIER, so
// the STANDARD entry is closed, the GLACIER one is given the location and
// agrees with the listing, and no entry is opened beside it.
func TestPlanReconcile_GroupsAnUnlocatedEntryWithItsUploadsLocatedOnes(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	b := siblingOf("b", "p", config.StorageClassGlacier)
	out, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{glacierListing(testLocation)}}, a, b)

	assert.Equal(t, []ReconcileCode{ReconcileLocated, ReconcileClassClosed}, codesOf(rep), "no class_opened beside the GLACIER entry")
	assert.Equal(t, b.ID, rep.Changes[0].EntryID)
	assert.Equal(t, a.ID, rep.Changes[1].EntryID)
	assert.Equal(t, testLocation, entryByID(t, out, b.ID).Location)
	assert.Empty(t, entryByID(t, out, b.ID).Closes, "it stands for what is listed")
	assert.Equal(t, 1, rep.Unchanged)
	assert.Zero(t, rep.Unlocated, "it was checked")
	assert.Empty(t, rep.Skipped)
	assert.Len(t, out.Entries, 2, "one entry stands for the GLACIER data")

	again, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{glacierListing(testLocation)}}, out.Entries...)
	assert.Empty(t, rep.Changes, "idempotent")
	assert.Len(t, again.Entries, 2)
}

// TestPlanReconcile_AnUnlocatedEntryOfAGoneUploadIsClosed: none of the
// upload is under the location its located entry is recorded under. That
// entry is closed; the unlocated one is matched there only by where its
// sibling is recorded, which says nothing of where it is, so it stays open,
// with the --location that checks it, unless that --location is given: then
// it is given the location and closed with its sibling, not left open to
// accrue for data that is gone (#1969 review).
func TestPlanReconcile_AnUnlocatedEntryOfAGoneUploadIsClosed(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	b := siblingOf("b", "p", config.StorageClassGlacier)
	gone := []ReconcileListing{listingAt(testLocation, nil)}

	t.Run("no --location", func(t *testing.T) {
		out, rep := planOf(t, ReconcileRequest{Listings: gone}, a, b)
		require.Equal(t, []ReconcileCode{ReconcileGone}, codesOf(rep))
		assert.Equal(t, a.ID, rep.Changes[0].EntryID)
		require.Equal(t, []ReconcileCode{ReconcileNotFound}, skipCodes(rep))
		assert.Equal(t, b.ID, rep.Skipped[0].EntryID)
		assert.Equal(t, `it has no location, and its upload's other entries are recorded under "`+testLocation+
			`", where none of its upload is listed, which alone doesn't close it; it stays open: --location `+testLocation+` checks it there`,
			rep.Skipped[0].Reason)
		assert.Empty(t, rep.Skipped[0].Location)
		e := entryByID(t, out, b.ID)
		assert.Empty(t, e.Location)
		assert.Empty(t, e.Closes, "it stays open")
		assert.Zero(t, rep.Unlocated, "it is reported")
	})
	t.Run("a --location names it", func(t *testing.T) {
		out, rep := planOf(t, ReconcileRequest{Listings: gone, Given: []string{testLocation}}, a, b)
		require.Equal(t, []ReconcileCode{ReconcileLocated, ReconcileGone, ReconcileGone}, codesOf(rep))
		assert.Equal(t, b.ID, rep.Changes[0].EntryID)
		assert.Equal(t, `its upload's other entries are recorded under "`+testLocation+`", which --location names`, rep.Changes[0].Detail,
			"it wasn't found there: none of it is")
		assert.Empty(t, rep.Skipped)
		for _, e := range out.Entries {
			require.Len(t, e.Closes, 1, e.ID)
			assert.True(t, e.Closes[0].Whole, e.ID)
			assert.Equal(t, testLocation, e.Location, e.ID)
		}
	})
}

// TestPlanReconcile_AnUnlocatedEntryWhoseSiblingIsntListed: with a project,
// the locations of another project's entries aren't listed, but the
// unlocated entry's upload is still recorded there. Found under a
// --location too, which copy it stands for can't be told (ambiguous); not
// found under one, it stays open, and the reason names the --location that
// checks it.
func TestPlanReconcile_AnUnlocatedEntryWhoseSiblingIsntListed(t *testing.T) {
	const other = "s3://b/q"
	a := locatedEntry("a", "q", config.StorageClassStandard, gib, gib, 1)
	a.Location = other
	b := siblingOf("b", "p", config.StorageClassGlacier)

	t.Run("found under a --location", func(t *testing.T) {
		out, rep := planOf(t, ReconcileRequest{Project: "p", Listings: []ReconcileListing{glacierListing(testLocation)},
			Given: []string{testLocation}}, a, b)
		assert.Empty(t, rep.Changes)
		require.Equal(t, []ReconcileCode{ReconcileAmbiguous}, skipCodes(rep))
		assert.Contains(t, rep.Skipped[0].Reason, `"`+other+`"`)
		assert.Empty(t, entryByID(t, out, b.ID).Location)
	})
	t.Run("no --location", func(t *testing.T) {
		out, rep := planOf(t, ReconcileRequest{Project: "p"}, a, b)
		assert.Empty(t, rep.Changes)
		require.Equal(t, []ReconcileCode{ReconcileNotFound}, skipCodes(rep))
		assert.Equal(t, `it has no location, and its upload's other entries are recorded under "`+other+
			`", which this run doesn't list; it stays open: --location `+other+` checks it there`, rep.Skipped[0].Reason)
		assert.Zero(t, rep.Unlocated, "it is reported")
		assert.Empty(t, entryByID(t, out, b.ID).Location)
	})
}

// TestPlanReconcile_AnUnlocatedEntryInAnotherProjectIsMixed: the unlocated
// entry of a listed upload in another project than its located sibling
// makes the upload mixed_projects, as a deletion leaves it (#1913): which
// project the data listed is whose can't be told, so nothing is closed or
// opened. With a project, the other's entry still counts, and isn't given
// a location.
func TestPlanReconcile_AnUnlocatedEntryInAnotherProjectIsMixed(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	b := siblingOf("b", "q", config.StorageClassGlacier)
	for name, tc := range map[string]struct {
		project string
		codes   []ReconcileCode
	}{
		"every project": {"", []ReconcileCode{ReconcileLocated}},
		"project p":     {"p", nil},
	} {
		t.Run(name, func(t *testing.T) {
			out, rep := planOf(t, ReconcileRequest{Project: tc.project, Listings: []ReconcileListing{glacierListing(testLocation)}}, a, b)
			assert.Equal(t, tc.codes, codesOf(rep), "no class_closed, no class_opened")
			assert.Equal(t, []ReconcileCode{ReconcileMixedProjects, ReconcileMixedProjects}, skipCodes(rep))
			assert.Len(t, out.Entries, 2)
			for _, e := range out.Entries {
				assert.Empty(t, e.Closes, e.ID)
			}
			assert.Zero(t, rep.Unlocated)
		})
	}
}

// TestPlanReconcile_AnUnlocatedEntryOfAnUploadRecordedInTwoPlaces: an
// unlocated entry whose upload's located entries are under two locations,
// or is found under a --location besides its siblings' one, can't be told
// to stand for either copy, and is left as it is (ambiguous). Found only
// where its siblings are, it is grouped with them.
func TestPlanReconcile_AnUnlocatedEntryOfAnUploadRecordedInTwoPlaces(t *testing.T) {
	const other = "s3://b/q"
	a := locatedEntry("a", "p", config.StorageClassGlacier, gib, gib, 1)
	b := siblingOf("b", "p", config.StorageClassStandard)
	elsewhere := a
	elsewhere.ID, elsewhere.Location = "c", other

	t.Run("siblings under two", func(t *testing.T) {
		out, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{glacierListing(testLocation), glacierListing(other)}}, a, elsewhere, b)
		require.Equal(t, []ReconcileCode{ReconcileAmbiguous}, skipCodes(rep))
		assert.Equal(t, b.ID, rep.Skipped[0].EntryID)
		e := entryByID(t, out, b.ID)
		assert.Empty(t, e.Location)
		assert.Empty(t, e.Closes)
	})
	t.Run("a --location besides its siblings'", func(t *testing.T) {
		_, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{glacierListing(testLocation), glacierListing(other)},
			Given: []string{other}}, a, b)
		assert.Contains(t, skipCodes(rep), ReconcileAmbiguous)
	})
	t.Run("a --location that is its siblings'", func(t *testing.T) {
		out, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{glacierListing(testLocation)},
			Given: []string{testLocation}}, a, b)
		require.Equal(t, []ReconcileCode{ReconcileLocated, ReconcileClassClosed}, codesOf(rep))
		assert.Equal(t, b.ID, rep.Changes[1].EntryID, "the STANDARD entry, which none of the upload is in")
		assert.Equal(t, testLocation, entryByID(t, out, b.ID).Location)
	})
	t.Run("a closed sibling elsewhere", func(t *testing.T) {
		closed := elsewhere
		closed.Closes = []AccrualClose{{ID: "del", At: day(2027, 2, 1), Whole: true, Reason: CloseDelete}}
		_, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{glacierListing(testLocation), listingAt(other, nil)}}, a, closed, b)
		assert.Equal(t, []ReconcileCode{ReconcileLocated, ReconcileClassClosed}, codesOf(rep), "a closed entry stands for no copy")
		assert.Empty(t, rep.Skipped)
	})
	t.Run("another location listed holds it", func(t *testing.T) {
		// Listed for another upload's entry, not given: it is a copy all the
		// same.
		_, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{glacierListing(testLocation), glacierListing(other)}}, a, b)
		require.Equal(t, []ReconcileCode{ReconcileAmbiguous}, skipCodes(rep))
		assert.Equal(t, b.ID, rep.Skipped[0].EntryID)
	})
}

// TestPlanReconcile_TwoEntriesUnderOneLocationAreOneCandidate: an upload's
// two located entries under one location (an --auto-tier upload's two
// classes) are one place its unlocated entry may be, not two: it is located
// there, not left ambiguous.
func TestPlanReconcile_TwoEntriesUnderOneLocationAreOneCandidate(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	c := locatedEntry("c", "p", config.StorageClassGlacier, gib, gib, 1)
	c.UploadID = a.UploadID
	b := siblingOf("b", "p", config.StorageClassDeepArchive)
	data := map[string]ListedClass{"STANDARD": {Bytes: gib, Objects: 1}, "GLACIER": {Bytes: gib, Objects: 1}, "DEEP_ARCHIVE": {Bytes: gib, Objects: 1}}
	out, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-a": storedUpload(data)})}}, a, c, b)
	assert.Equal(t, []ReconcileCode{ReconcileLocated}, codesOf(rep))
	assert.Empty(t, rep.Skipped)
	assert.Equal(t, 3, rep.Unchanged)
	assert.Equal(t, testLocation, entryByID(t, out, b.ID).Location)
}

// TestPlanReconcile_AnAmbiguousReasonIsSorted: the locations an ambiguous
// entry's reason names are sorted, whatever the order of the ledger's
// entries and of the listings, so a run's report is the same each time.
func TestPlanReconcile_AnAmbiguousReasonIsSorted(t *testing.T) {
	const first, last = "s3://b/a", "s3://b/z"
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	a.Location = last
	c := locatedEntry("c", "p", config.StorageClassGlacier, gib, gib, 1)
	c.UploadID, c.Location = a.UploadID, first
	b := siblingOf("b", "p", config.StorageClassDeepArchive)
	data := storedUpload(dataIn("STANDARD", gib, 1))
	listings := []ReconcileListing{listingAt(last, map[string]ListedUpload{"up-a": data}), listingAt(first, map[string]ListedUpload{"up-a": data})}
	const want = `it has no location, and its upload is under, or recorded under, each of "` + first + `", "` + last + `"; it stays open`
	for name, tc := range map[string]struct {
		entries  []AccrualEntry
		listings []ReconcileListing
	}{
		"as recorded": {[]AccrualEntry{a, c, b}, listings},
		"reversed":    {[]AccrualEntry{b, c, a}, []ReconcileListing{listings[1], listings[0]}},
	} {
		t.Run(name, func(t *testing.T) {
			_, rep := planOf(t, ReconcileRequest{Listings: tc.listings}, tc.entries...)
			var reasons []string
			for _, s := range rep.Skipped {
				if s.EntryID == b.ID {
					reasons = append(reasons, s.Reason)
				}
			}
			assert.Equal(t, []string{want}, reasons)
		})
	}
}

// TestPlanReconcile_AnUnlocatedEntryIsntLocatedInAMissingBucket: an
// unlocated entry is never given a location in a bucket S3 says doesn't
// exist, so --apply never saves one there. Confirmed gone (--bucket-gone),
// with a --location naming it, it is closed with its sibling as it was
// recorded, with no location; not confirmed, it is left open with no
// location; with no --location, it stays open and the reason names the
// --location that checks it (#1969 review).
func TestPlanReconcile_AnUnlocatedEntryIsntLocatedInAMissingBucket(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	b := siblingOf("b", "p", config.StorageClassGlacier)
	missing := []ReconcileListing{{Location: testLocation, Region: "us-east-1", BucketMissing: true}}
	for _, tc := range []struct {
		name  string
		req   ReconcileRequest
		codes []ReconcileCode
		skips []ReconcileCode
	}{
		{"confirmed gone", ReconcileRequest{Listings: missing, Given: []string{testLocation}, BucketsGone: []string{"b"}},
			[]ReconcileCode{ReconcileBucketGone, ReconcileBucketGone}, nil},
		{"not confirmed", ReconcileRequest{Listings: missing, Given: []string{testLocation}},
			nil, []ReconcileCode{ReconcileBucketNotFound, ReconcileBucketNotFound}},
		{"no --location", ReconcileRequest{Listings: missing, BucketsGone: []string{"b"}},
			[]ReconcileCode{ReconcileBucketGone}, []ReconcileCode{ReconcileNotFound}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, rep := planOf(t, tc.req, a, b)
			assert.Equal(t, tc.codes, codesOf(rep))
			assert.Equal(t, tc.skips, skipCodes(rep))
			assert.Empty(t, entryByID(t, out, b.ID).Location, "never saved under a bucket S3 says is missing")
			for _, c := range rep.Changes {
				assert.Equal(t, testLocation, c.Location, "the report says where it was matched")
			}
			for _, s := range rep.Skipped {
				if s.EntryID == b.ID && s.Code == ReconcileNotFound {
					assert.Contains(t, s.Reason, "in a bucket S3 says doesn't exist; it stays open: --location "+testLocation+" checks it there")
				}
			}
		})
	}
}
