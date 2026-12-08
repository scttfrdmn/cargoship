package cost

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #1969 review: reconcile errs high, never low, on negative evidence. None of
// an upload being under the location its entries are recorded under closes
// them as gone only when no location this run lists holds it either, that
// none of its open entries is recorded under: moved outside CargoShip (as
// #1426 supports), it is still stored, and its entries stand for it.

// movedTo is where the tests' upload "up-a" was moved: a location listed for
// another upload's entry.
const movedTo = "s3://m/x"

// movedReasonEnd is how a moved entry's reason ends: what the user needs to
// know is that its entries stay open at their recorded rates, so nothing
// needs doing for cost, and when they close (#1969 review, round 2).
const movedReasonEnd = "it may have been moved there, so it stays open, counted at its recorded rate, and nothing needs to be done " +
	"for its cost; the data there isn't adopted beside it, and it is closed once no location listed holds its upload"

// movedListings is testLocation, listing nothing of "up-a", and movedTo,
// listing it, 1 GiB in STANDARD and in GLACIER, beside upload "up-c".
func movedListings() []ReconcileListing {
	data := map[string]ListedClass{"STANDARD": {Bytes: gib, Objects: 1}, "GLACIER": {Bytes: gib, Objects: 1}}
	return []ReconcileListing{
		listingAt(testLocation, map[string]ListedUpload{"up-z": storedUpload(dataIn("STANDARD", gib, 1))}),
		listingAt(movedTo, map[string]ListedUpload{"up-a": storedUpload(data), "up-c": storedUpload(dataIn("STANDARD", gib, 1))}),
	}
}

// movedEntries is "up-a"'s entries, its STANDARD one at testLocation in
// project sibling and its GLACIER one with no location in "p", and the
// entries movedTo and testLocation are listed for, in "p".
func movedEntries(sibling string) []AccrualEntry {
	a := locatedEntry("a", sibling, config.StorageClassStandard, gib, gib, 1)
	b := siblingOf("b", "p", config.StorageClassGlacier)
	c := locatedEntry("c", "p", config.StorageClassStandard, gib, gib, 1)
	c.Location = movedTo
	z := locatedEntry("z", "p", config.StorageClassStandard, gib, gib, 1)
	return []AccrualEntry{a, b, c, z}
}

// TestPlanReconcile_AnUploadMovedElsewhereIsntClosed: "up-a" was moved from
// testLocation to movedTo, which this run lists for "up-c". Neither of its
// entries is closed, nor the unlocated one given a location; the located
// one is reported moved, naming movedTo, and the unlocated one ambiguous,
// naming both; and the data at movedTo isn't adopted beside them. Before,
// both were closed as gone, and nothing said where the upload was.
func TestPlanReconcile_AnUploadMovedElsewhereIsntClosed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sibling string
		req     ReconcileRequest
		// moved is whether the located entry is in scope, and reported moved.
		moved bool
	}{
		{"every project", "p", ReconcileRequest{}, true},
		{"its located entry in another project", "q", ReconcileRequest{}, true},
		{"--project p --location", "p", ReconcileRequest{Project: "p", Given: []string{testLocation}}, true},
		{"--project p --location, its located entry in another project", "q", ReconcileRequest{Project: "p", Given: []string{testLocation}}, false},
		{"--project p --adopt", "p", ReconcileRequest{Project: "p", Adopt: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.Listings = movedListings()
			entries := movedEntries(tc.sibling)
			out, rep := planOf(t, tc.req, entries...)

			assert.Empty(t, rep.Changes, "nothing closed, located or opened")
			require.Len(t, out.Entries, len(entries), "nothing adopted")
			for _, e := range out.Entries {
				assert.Empty(t, e.Closes, e.ID)
			}
			assert.Empty(t, entryByID(t, out, "b").Location)
			assert.Empty(t, rep.Untracked, "the data at %s isn't reported adoptable", movedTo)
			skips := map[string]ReconcileSkip{}
			for _, s := range rep.Skipped {
				skips[s.EntryID] = s
			}
			assert.Equal(t, ReconcileAmbiguous, skips["b"].Code)
			assert.Contains(t, skips["b"].Reason, `"`+movedTo+`"`)
			if !tc.moved {
				assert.NotContains(t, skips, "a", "another project's entry isn't reported")
				return
			}
			assert.Equal(t, ReconcileMoved, skips["a"].Code)
			assert.Equal(t, testLocation, skips["a"].Location)
			assert.Equal(t, `its upload is stored under "`+movedTo+`", not under "`+testLocation+`", where it is recorded: `+movedReasonEnd, skips["a"].Reason)
		})
	}
}

// TestPlanReconcile_ALocatedEntryOfAnUploadMovedElsewhere: with no
// unlocated entry, "up-a"'s located entry is reported moved, not closed, and
// the data at movedTo isn't adopted beside it, which would count it twice.
// Its bucket confirmed gone (--bucket-gone), it is moved too. Recorded under
// movedTo as well, the upload's copy there has its own entry, so the one at
// testLocation is closed as gone.
func TestPlanReconcile_ALocatedEntryOfAnUploadMovedElsewhere(t *testing.T) {
	entries := func() []AccrualEntry {
		e := movedEntries("p")
		return []AccrualEntry{e[0], e[2], e[3]}
	}
	t.Run("moved", func(t *testing.T) {
		for _, adopt := range []bool{false, true} {
			out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: adopt, Listings: movedListings()}, entries()...)
			assert.Empty(t, rep.Changes, "adopt %v", adopt)
			assert.Len(t, out.Entries, 3, "adopt %v", adopt)
			require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep), "adopt %v", adopt)
			assert.Equal(t, "a", rep.Skipped[0].EntryID)
			assert.Empty(t, rep.Untracked, "adopt %v", adopt)
		}
	})
	t.Run("its bucket gone", func(t *testing.T) {
		listings := movedListings()
		listings[0] = ReconcileListing{Location: testLocation, Region: "us-east-1", BucketMissing: true}
		e := entries()
		_, rep := planOf(t, ReconcileRequest{Listings: listings, BucketsGone: []string{"b"}}, e[0], e[1])
		assert.Empty(t, rep.Changes)
		require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
		assert.Equal(t, `its upload is stored under "`+movedTo+`", not under "`+testLocation+
			`", where it is recorded, whose bucket "b" is gone, as S3 answered and you confirmed (--bucket-gone): `+movedReasonEnd, rep.Skipped[0].Reason)
	})
	t.Run("stored in two other places", func(t *testing.T) {
		const also = "s3://a/x"
		listings := movedListings()
		listings = append(listings, listingAt(also, map[string]ListedUpload{"up-a": storedUpload(dataIn("STANDARD", gib, 1))}))
		_, rep := planOf(t, ReconcileRequest{Listings: listings}, entries()...)
		require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
		assert.Contains(t, rep.Skipped[0].Reason, `stored under "`+also+`", "`+movedTo+`", not under`, "sorted")
	})
	t.Run("a copy with its own entry", func(t *testing.T) {
		copied := locatedEntry("d", "p", config.StorageClassStandard, gib, gib, 1)
		copied.UploadID, copied.Location = "up-a", movedTo
		glacier := locatedEntry("g", "p", config.StorageClassGlacier, gib, gib, 1)
		glacier.UploadID, glacier.Location = "up-a", movedTo
		_, rep := planOf(t, ReconcileRequest{Listings: movedListings()}, append(entries(), copied, glacier)...)
		require.Equal(t, []ReconcileCode{ReconcileGone}, codesOf(rep))
		assert.Equal(t, "a", rep.Changes[0].EntryID)
		assert.Empty(t, rep.Skipped)
	})
}
