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
// #1426 supports), it is still stored, and its entries stand for it. They
// stand for all of it only when it is at one such location, and they count
// at least what is stored there, class by class; otherwise the data there is
// reported untracked, and adoptable (round 3).

// movedTo is where the tests' upload "up-a" was moved: a location listed for
// another upload's entry.
const movedTo = "s3://m/x"

// movedCovered is how a moved entry of project p's reason ends, in a run
// without --adopt, when it counts what the one location holding its upload
// stores (#1969 review, round 3). It names the run that closes it and adopts
// the data there (#1979).
func movedCovered(p string) string {
	return "it may have been moved there, so it stays open, counted at its recorded rate; it counts at least what is " +
		"stored there, class by class, so the data there isn't adopted beside it: budget reconcile \"" + p +
		"\" --adopt closes it and adopts the data there, as S3 bills a move"
}

// movedUncovered is how a moved entry of project p's reason ends, in a run
// without --adopt, when the data elsewhere is more than it counts (#1969
// review, round 3). Round 4's said --adopt opened entries beside it, "which
// the next run closes as gone", which a run of p never did while a location
// stayed denied (L1); --adopt now closes it in the same run (#1979).
func movedUncovered(p string) string {
	return "it may have been moved there, so it stays open, counted at its recorded rate; the data there is more than it counts " +
		"(another class, more bytes or objects, or another copy), so it is reported untracked: budget reconcile \"" + p +
		"\" --adopt closes it and adopts the data there, as S3 bills a move"
}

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
// naming both. Together they count what is at movedTo, class by class, so
// it isn't adopted beside them. Before, both were closed as gone, and
// nothing said where the upload was. A run of p with --adopt closes them and
// adopts the data there (TestPlanReconcile_AMoveClosesItsLooseEntries,
// #1979); one of p whose located entry is q's leaves them.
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
		{"--project p --adopt, its located entry in another project", "q", ReconcileRequest{Project: "p", Adopt: true}, false},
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
			why := movedCovered(tc.sibling)
			if tc.sibling != "p" {
				// A run of q with --adopt can't close p's "b" with "a", so
				// it refuses a's move, and the reason names no run that
				// books it (#1979 review, round 4, F6).
				why = `it may have been moved there, so it stays open, counted at its recorded rate, and its move can't be booked: ` +
					`entry "b" (project "p", with no location) may stand for part of its upload, and a run of project "q" doesn't change it`
			}
			assert.Equal(t, `its upload is stored under "`+movedTo+`", not under "`+testLocation+`", where it is recorded: `+why, skips["a"].Reason)
		})
	}
}

// TestPlanReconcile_AnUnlocatedEntryDoesntHideMoreThanItCounts: "up-a"'s
// entries, the located one moved and the unlocated one, count its STANDARD
// and GLACIER GiB at movedTo, but not its DEEP_ARCHIVE one, so the data
// there is reported untracked. An entry with no location keeps its upload's
// data elsewhere from being reported, but not data a moved entry counts
// less of (#1969 review, round 3).
func TestPlanReconcile_AnUnlocatedEntryDoesntHideMoreThanItCounts(t *testing.T) {
	listings := movedListings()
	listings[1].Uploads["up-a"] = storedUpload(map[string]ListedClass{
		"STANDARD": {Bytes: gib, Objects: 1}, "GLACIER": {Bytes: gib, Objects: 1}, "DEEP_ARCHIVE": {Bytes: gib, Objects: 1},
	})
	_, rep := planOf(t, ReconcileRequest{Listings: listings}, movedEntries("p")...)
	require.Len(t, rep.Untracked, 1)
	assert.Equal(t, movedTo, rep.Untracked[0].Location)
	assert.Equal(t, "up-a", rep.Untracked[0].UploadID)
}

// TestPlanReconcile_ALocatedEntryOfAnUploadMovedElsewhere: with no
// unlocated entry, "up-a"'s located entry is reported moved, not closed. It
// counts only the STANDARD GiB at movedTo, not the GLACIER one, so the data
// there is reported untracked, naming it (#1969 review, round 3: r2 kept it
// from both, so the ledger never counted the GLACIER GiB). --adopt closes it
// and adopts the data there, as S3 bills a move (#1979). Its bucket
// confirmed gone (--bucket-gone), it is moved too. Recorded under movedTo as well, the upload's copy there has its own
// entry, so the one at testLocation is closed as gone.
func TestPlanReconcile_ALocatedEntryOfAnUploadMovedElsewhere(t *testing.T) {
	entries := func() []AccrualEntry {
		e := movedEntries("p")
		return []AccrualEntry{e[0], e[2], e[3]}
	}
	const named = `entry "a" (project "p", under "` + testLocation + `", where none of its upload is stored: moved) may stand for part of it, and stays open`
	t.Run("moved", func(t *testing.T) {
		out, rep := planOf(t, ReconcileRequest{Project: "p", Listings: movedListings()}, entries()...)
		assert.Empty(t, rep.Changes)
		assert.Len(t, out.Entries, 3)
		require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
		assert.Equal(t, "a", rep.Skipped[0].EntryID)
		assert.Equal(t, `its upload is stored under "`+movedTo+`", not under "`+testLocation+`", where it is recorded: `+movedUncovered("p"), rep.Skipped[0].Reason)
		require.Len(t, rep.Untracked, 1)
		x := rep.Untracked[0]
		assert.Equal(t, ReconcileUntracked, x.Code)
		assert.Equal(t, movedTo, x.Location)
		assert.Equal(t, "up-a", x.UploadID)
		assert.Equal(t, int64(2*gib), x.Bytes)
		assert.Equal(t, "no open entry stands for all of it: "+named+`; budget reconcile "p" --adopt adopts it, and closes the moved entries, as S3 bills a move`, x.Reason)
	})
	t.Run("moved with --adopt", func(t *testing.T) {
		out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: movedListings()}, entries()...)
		require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened, ReconcileMovedOpened}, codesOf(rep))
		assert.Equal(t, "a", rep.Changes[0].EntryID)
		for _, c := range rep.Changes[1:] {
			assert.Equal(t, movedTo, c.Location)
		}
		assert.Len(t, out.Entries, 5)
		assert.NotEmpty(t, entryByID(t, out, "a").Closes, "closed in the same run, not the next")
		assert.Empty(t, rep.Skipped)
		assert.Empty(t, rep.Untracked)
	})
	t.Run("counting what is there", func(t *testing.T) {
		listings := movedListings()
		listings[1].Uploads["up-a"] = storedUpload(dataIn("STANDARD", gib, 1))
		out, rep := planOf(t, ReconcileRequest{Project: "p", Listings: listings}, entries()...)
		assert.Empty(t, rep.Changes)
		assert.Len(t, out.Entries, 3)
		require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
		assert.Equal(t, `its upload is stored under "`+movedTo+`", not under "`+testLocation+`", where it is recorded: `+movedCovered("p"), rep.Skipped[0].Reason)
		assert.Empty(t, rep.Untracked)

		// With --adopt, it is closed and the data there adopted in its place
		// (#1979): the data there isn't adopted beside it, which a covered
		// entry already kept from --adopt.
		_, adopted := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, entries()...)
		assert.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(adopted))
		assert.Empty(t, adopted.Skipped)
	})
	t.Run("more bytes or objects than it counts", func(t *testing.T) {
		for name, m := range map[string]ListedClass{"bytes": {Bytes: 2 * gib, Objects: 1}, "objects": {Bytes: gib, Objects: 2}} {
			listings := movedListings()
			listings[1].Uploads["up-a"] = storedUpload(map[string]ListedClass{"STANDARD": m})
			_, rep := planOf(t, ReconcileRequest{Project: "p", Listings: listings}, entries()...)
			require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep), name)
			assert.Equal(t, `its upload is stored under "`+movedTo+`", not under "`+testLocation+`", where it is recorded: `+movedUncovered("p"), rep.Skipped[0].Reason, name)
			require.Len(t, rep.Untracked, 1, name)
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
			`", where it is recorded, whose bucket "b" is gone, as S3 answered and you confirmed (--bucket-gone): `+movedUncovered("p"), rep.Skipped[0].Reason)
		require.Len(t, rep.Untracked, 1)
		assert.Equal(t, movedTo, rep.Untracked[0].Location)
	})
	t.Run("stored in two other places", func(t *testing.T) {
		const also = "s3://a/x"
		listings := movedListings()
		listings[1].Uploads["up-a"] = storedUpload(dataIn("STANDARD", gib, 1))
		listings = append(listings, listingAt(also, map[string]ListedUpload{"up-a": storedUpload(dataIn("STANDARD", gib, 1))}))
		_, rep := planOf(t, ReconcileRequest{Listings: listings}, entries()...)
		require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
		assert.Equal(t, `its upload is stored under "`+also+`", "`+movedTo+`", not under "`+testLocation+`", where it is recorded: `+movedUncovered("p"),
			rep.Skipped[0].Reason, "sorted; each copy counts as much as it does, but not both")
		var at []string
		for _, x := range rep.Untracked {
			at = append(at, x.Location)
		}
		assert.Equal(t, []string{movedTo, also}, at, "each copy is reported")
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

// TestPlanReconcile_AMovedEntryDoesntHideMoreThanItCounts is the #1969
// review's round-3 case: "up-a" was 1 GiB of DEEP_ARCHIVE at testLocation,
// restored and copied as 10 GiB of STANDARD to two other locations, and
// deleted at testLocation. Its entry stays open as moved, and both copies
// are reported untracked; --adopt adopts both, and closes the entry, as S3
// bills a move (#1979). Round 2 kept both from --adopt and reported
// neither, so the ledger counted 1 GiB of DEEP_ARCHIVE for 20 GiB of
// STANDARD for good.
func TestPlanReconcile_AMovedEntryDoesntHideMoreThanItCounts(t *testing.T) {
	const m, n = "s3://m/x", "s3://n/x"
	a := locatedEntry("a", "p", config.StorageClassDeepArchive, gib, gib, 1)
	copyOf := func() ListedUpload { return storedUpload(dataIn("STANDARD", 10*gib, 10)) }
	listings := []ReconcileListing{
		listingAt(testLocation, map[string]ListedUpload{}),
		listingAt(m, map[string]ListedUpload{"up-a": copyOf()}),
		listingAt(n, map[string]ListedUpload{"up-a": copyOf()}),
	}
	t.Run("reported", func(t *testing.T) {
		_, rep := planOf(t, ReconcileRequest{Project: "p", Listings: listings}, a)
		require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
		var at []string
		for _, x := range rep.Untracked {
			assert.Equal(t, ReconcileUntracked, x.Code)
			assert.Equal(t, int64(10*gib), x.Bytes)
			at = append(at, x.Location)
		}
		assert.Equal(t, []string{m, n}, at)
	})
	t.Run("adopted", func(t *testing.T) {
		out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a)
		require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened, ReconcileMovedOpened}, codesOf(rep))
		assert.Empty(t, rep.Untracked)
		var stored int64
		for _, e := range out.Entries {
			if e.Origin == AccrualReconciled {
				assert.Equal(t, config.StorageClassStandard, e.Class)
				stored += e.StoredBytes
			}
		}
		assert.Equal(t, int64(20*gib), stored, "both copies counted")
		assert.NotEmpty(t, entryByID(t, out, "a").Closes, "closed in the move, its 180-day minimum booked")
	})
}

// TestPlanReconcile_AScopedRunDoesntAdoptAnotherProjectsMovedUpload is the
// #1969 review's round-3 F2: "up-a" is project "p"'s, recorded at
// testLocation and moved to movedTo, and a run of project q with --adopt
// lists every location. It doesn't adopt "up-a" into q beside "a": the
// next run would then close "a" as gone, its copy at movedTo now sited, so
// the upload's spend moved to q. The reason names the run that adopts it
// (round 4: `budget reconcile "p" --adopt`, which lists movedTo too).
func TestPlanReconcile_AScopedRunDoesntAdoptAnotherProjectsMovedUpload(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	z := locatedEntry("z", "q", config.StorageClassStandard, gib, gib, 1)
	c := locatedEntry("c", "q", config.StorageClassStandard, gib, gib, 1)
	c.Location = movedTo
	covered := storedUpload(dataIn("STANDARD", gib, 1))
	more := storedUpload(dataIn("STANDARD", 2*gib, 2))
	for _, tc := range []struct {
		name     string
		listings []ReconcileListing
		entries  []AccrualEntry
		// reason is the untracked report's, "" for none: the data at movedTo
		// is tracked.
		reason string
	}{
		{"q listed at both, and a counts it", []ReconcileListing{
			listingAt(testLocation, map[string]ListedUpload{"up-z": storedUpload(dataIn("STANDARD", gib, 1))}),
			listingAt(movedTo, map[string]ListedUpload{"up-a": covered, "up-c": storedUpload(dataIn("STANDARD", gib, 1))}),
		}, []AccrualEntry{a, z, c}, ""},
		{"q listed at both, and a counts less", []ReconcileListing{
			listingAt(testLocation, map[string]ListedUpload{"up-z": storedUpload(dataIn("STANDARD", gib, 1))}),
			listingAt(movedTo, map[string]ListedUpload{"up-a": more, "up-c": storedUpload(dataIn("STANDARD", gib, 1))}),
		}, []AccrualEntry{a, z, c},
			`entry "a" (project "p", under "` + testLocation + `", where none of its upload is stored: moved) may stand for part of it, and stays open, ` +
				`so a run of project "q" doesn't adopt it: budget reconcile "p" --adopt opens it there`},
		{"testLocation not listed", []ReconcileListing{
			listingAt(movedTo, map[string]ListedUpload{"up-a": covered, "up-c": storedUpload(dataIn("STANDARD", gib, 1))}),
		}, []AccrualEntry{a, c},
			`its upload has an open entry under "` + testLocation + `", which this run doesn't list, and which may stand for it, so it isn't adopted: ` +
				`a run that lists it (--location ` + testLocation + `) checks there`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, rep := planOf(t, ReconcileRequest{Project: "q", Adopt: true, Listings: tc.listings}, tc.entries...)
			assert.Empty(t, rep.Changes, "nothing adopted into q")
			assert.Len(t, out.Entries, len(tc.entries))
			assert.Empty(t, rep.Skipped, "p's entry isn't q's to report")
			if tc.reason == "" {
				assert.Empty(t, rep.Untracked)
				return
			}
			require.Len(t, rep.Untracked, 1)
			assert.Equal(t, ReconcileUntracked, rep.Untracked[0].Code)
			assert.Equal(t, tc.reason, rep.Untracked[0].Reason)
		})
	}
	t.Run("an entry under a location this run doesn't list", func(t *testing.T) {
		mine := locatedEntry("a", "q", config.StorageClassStandard, gib, gib, 1)
		_, rep := planOf(t, ReconcileRequest{Project: "q", Adopt: true, Listings: []ReconcileListing{
			listingAt(movedTo, map[string]ListedUpload{"up-a": covered, "up-c": storedUpload(dataIn("STANDARD", gib, 1))}),
		}}, mine, c)
		assert.Empty(t, rep.Changes)
		require.Len(t, rep.Untracked, 1)
		assert.Equal(t, `its upload has an open entry under "`+testLocation+`", which this run doesn't list, and which may stand for it, so it isn't adopted: `+
			`a run that lists it (--location `+testLocation+`) checks there`, rep.Untracked[0].Reason)
	})
}

// TestPlanReconcile_AnUnconfirmedMissingBucketsUploadElsewhereIsAdoptable:
// in a bucket S3 says is missing, unconfirmed (no --bucket-gone), the entry
// stays open, bucket_not_found, and the copy of its upload at movedTo is
// adopted beside it: a wrong endpoint answers NoSuchBucket for a bucket that
// exists, so the data there may be a second copy (#1969 review, round 3).
// That errs high, and heals: once the bucket is confirmed gone, the next
// run closes the entry, its upload sited at movedTo.
func TestPlanReconcile_AnUnconfirmedMissingBucketsUploadElsewhereIsAdoptable(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	c := locatedEntry("c", "p", config.StorageClassStandard, gib, gib, 1)
	c.Location = movedTo
	listings := []ReconcileListing{
		{Location: testLocation, Region: "us-east-1", BucketMissing: true},
		listingAt(movedTo, map[string]ListedUpload{"up-a": storedUpload(dataIn("STANDARD", gib, 1)), "up-c": storedUpload(dataIn("STANDARD", gib, 1))}),
	}
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a, c)
	require.Equal(t, []ReconcileCode{ReconcileBucketNotFound}, skipCodes(rep))
	require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep))
	assert.Equal(t, movedTo, rep.Changes[0].Location)

	_, next := planOf(t, ReconcileRequest{Project: "p", Listings: listings, BucketsGone: []string{"b"}}, out.Entries...)
	assert.Equal(t, []ReconcileCode{ReconcileBucketGone}, codesOf(next))
	assert.Equal(t, "a", next.Changes[0].EntryID)
}

// TestPlanReconcile_AManifestAloneIsntTheUploadStored: a location that
// stores only "up-a"'s manifest, partial manifest or compaction backup
// doesn't hold the upload (#1969 review, round 3), so it doesn't keep the
// entry at testLocation open as moved: none of its data is stored.
func TestPlanReconcile_AManifestAloneIsntTheUploadStored(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	c := locatedEntry("c", "p", config.StorageClassStandard, gib, gib, 1)
	c.Location = movedTo
	for name, u := range map[string]ListedUpload{
		"a final manifest":   {Manifest: true, Newest: recordedAt},
		"a partial manifest": {Other: 1, Newest: recordedAt},
	} {
		t.Run(name, func(t *testing.T) {
			_, rep := planOf(t, ReconcileRequest{Listings: []ReconcileListing{
				listingAt(testLocation, map[string]ListedUpload{}),
				listingAt(movedTo, map[string]ListedUpload{"up-a": u, "up-c": storedUpload(dataIn("STANDARD", gib, 1))}),
			}}, a, c)
			assert.Equal(t, []ReconcileCode{ReconcileGone}, codesOf(rep))
			assert.Empty(t, rep.Skipped)
		})
	}
}

// TestPlanReconcile_AScopedRunJudgesAsAnUnscopedOne: a run with a project
// lists every location, as one of every project does (#1969 review, round
// 4), so it judges its project's entries as that run does: on the same
// listings, the same changes and skips, with the same reasons, and the same
// untracked data (#1969 review, round 4, test gap). The untracked data can
// differ by design: under a location only another project's entries are
// recorded under, data only that project's entries may stand for is left
// out of a run of p, since that project's run reports it
// (TestPlanReconcile_AMovedEntryOwnsTheDataItMayStandFor). (Round 3's L2
// note, that a scoped run didn't check another project's locations, is gone
// with the divergence.)
func TestPlanReconcile_AScopedRunJudgesAsAnUnscopedOne(t *testing.T) {
	gone := locatedEntry("g", "p", config.StorageClassStandard, gib, gib, 1)
	theirs := locatedEntry("q1", "q", config.StorageClassStandard, gib, gib, 1)
	theirs.Location = movedTo
	entries := append(movedEntries("p"), gone, theirs)
	listings := movedListings()
	listings[1].Uploads["up-q1"] = storedUpload(dataIn("STANDARD", gib, 1))
	_, scoped := planOf(t, ReconcileRequest{Project: "p", Listings: listings}, entries...)
	_, every := planOf(t, ReconcileRequest{Listings: listings}, entries...)
	require.Equal(t, []ReconcileCode{ReconcileGone}, codesOf(scoped))
	assert.Equal(t, every.Changes, scoped.Changes)
	assert.Equal(t, every.Skipped, scoped.Skipped)
	assert.Equal(t, every.Untracked, scoped.Untracked)
	assert.Equal(t, `none of its upload's objects is stored under "`+testLocation+`"`, scoped.Changes[0].Detail)
}

// TestPlanReconcile_AScopedRunReportsOnlyItsProjectsMovedEntries: of an
// upload's moved entries in two projects, a run with --project reports its
// project's alone.
func TestPlanReconcile_AScopedRunReportsOnlyItsProjectsMovedEntries(t *testing.T) {
	entries := movedEntries("p")
	other := locatedEntry("q1", "q", config.StorageClassGlacier, gib, gib, 1)
	other.UploadID = "up-a"
	_, rep := planOf(t, ReconcileRequest{Project: "p", Listings: movedListings()}, entries[0], entries[2], entries[3], other)
	require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
	assert.Equal(t, "a", rep.Skipped[0].EntryID)
}

// changesByEntry is rep's change codes by entry, in order.
func changesByEntry(rep ReconcileReport) map[string][]ReconcileCode {
	out := map[string][]ReconcileCode{}
	for _, c := range rep.Changes {
		out[c.EntryID] = append(out[c.EntryID], c.Code)
	}
	return out
}

// TestReconcile_AnUnlocatedEntryIsLocatedAndRepricedInOneRun: an entry with
// no location that a run locates, by its upload's located entry or by a
// --location, is reconciled there as its upload's entries are (#1926), so
// one run whose prices changed both locates and re-prices it (#1883).
func TestReconcile_AnUnlocatedEntryIsLocatedAndRepricedInOneRun(t *testing.T) {
	both := map[string]ListedClass{"STANDARD": {Bytes: gib, Objects: 1}, "GLACIER": {Bytes: gib, Objects: 1}}
	for _, tc := range []struct {
		name    string
		entries []AccrualEntry
		req     ReconcileRequest
		want    map[string][]ReconcileCode
	}{
		{"beside its upload's located entry",
			[]AccrualEntry{locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1), siblingOf("b", "p", config.StorageClassGlacier)},
			ReconcileRequest{Listings: []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-a": storedUpload(both)})}},
			map[string][]ReconcileCode{"a": {ReconcileRepriced}, "b": {ReconcileLocated, ReconcileRepriced}}},
		{"under a --location",
			[]AccrualEntry{siblingOf("b", "p", config.StorageClassGlacier)},
			ReconcileRequest{Given: []string{testLocation}, Listings: []ReconcileListing{glacierListing(testLocation)}},
			map[string][]ReconcileCode{"b": {ReconcileLocated, ReconcileRepriced}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, rep := planPriced(t, AccrualLedger{Entries: tc.entries}, tc.req, repricer(1.5))
			assert.Equal(t, tc.want, changesByEntry(rep))
			assert.Empty(t, rep.Skipped)
			b := entryByID(t, out, "b")
			assert.Equal(t, testLocation, b.Location)
			require.Len(t, b.Repricings, 1)
			assert.Equal(t, reconcileAt, b.Repricings[0].At)
		})
	}
}

// TestReconcile_AMovedEntryIsntRepriced: an entry reported moved isn't
// matched to the data elsewhere, so it isn't re-priced, at a new price or
// none, nor reported as not re-priced; the entries matched to a listing
// are (#1979 comment: a moved entry keeps its recorded rate until it is
// moved to where its upload is).
func TestReconcile_AMovedEntryIsntRepriced(t *testing.T) {
	req := ReconcileRequest{Listings: movedListings()}
	out, rep := planPriced(t, AccrualLedger{Entries: movedEntries("p")}, req, repricer(1.5))
	assert.Equal(t, map[string][]ReconcileCode{"c": {ReconcileRepriced}, "z": {ReconcileRepriced}}, changesByEntry(rep))
	assert.ElementsMatch(t, []ReconcileCode{ReconcileMoved, ReconcileAmbiguous}, skipCodes(rep))
	assert.Empty(t, entryByID(t, out, "a").Repricings)
	assert.Empty(t, entryByID(t, out, "b").Repricings)

	_, rep = planPriced(t, AccrualLedger{Entries: movedEntries("p")}, req, unpriced("no price"))
	var ids []string
	for _, s := range rep.NotRepriced {
		ids = append(ids, s.EntryID)
	}
	assert.ElementsMatch(t, []string{"c", "z"}, ids, "only the entries matched to a listing")
}

// TestPlanReconcile_AScopedRunAdoptsOnlyItsProjectsData is the #1969
// review's round-4 N1, as the plan sees it once a run with a project lists
// every location: "up-a" is project "p"'s, recorded at testLocation, and
// moved to movedTo, where q's entry "c" is recorded, with more data than
// "a" counts; "up-x", there too, no entry stands for. A run of p with
// --adopt adopts "up-a" into p, closing "a" in the same run, as S3 bills a
// move (#1979), and not "up-x", which is under q's location and isn't p's;
// it doesn't report it either. A run of q adopts "up-x" and not "up-a",
// naming the run that does. The upload's spend stays in p. (Round 3's
// scoped run listed testLocation alone, and closed "a" as gone, and q's run
// then adopted "up-a": its spend moved to q.)
func TestPlanReconcile_AScopedRunAdoptsOnlyItsProjectsData(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	c := locatedEntry("c", "q", config.StorageClassStandard, gib, gib, 1)
	c.Location = movedTo
	listings := []ReconcileListing{
		listingAt(testLocation, map[string]ListedUpload{}),
		listingAt(movedTo, map[string]ListedUpload{
			"up-a": storedUpload(dataIn("STANDARD", 2*gib, 2)),
			"up-c": storedUpload(dataIn("STANDARD", gib, 1)),
			"up-x": storedUpload(dataIn("STANDARD", gib, 1)),
		}),
	}
	_, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a, c)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep), "a closed, and up-a adopted into p")
	assert.Equal(t, "a", rep.Changes[0].EntryID)
	assert.Equal(t, "p", rep.Changes[1].Project)
	assert.Equal(t, "up-a", rep.Changes[1].UploadID)
	assert.Empty(t, rep.Untracked, "up-x is under q's location, and isn't p's")
	assert.Empty(t, rep.Skipped)

	_, theirs := planOf(t, ReconcileRequest{Project: "q", Adopt: true, Listings: listings}, a, c)
	require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(theirs))
	assert.Equal(t, "up-x", theirs.Changes[0].UploadID)
	assert.Equal(t, "q", theirs.Changes[0].Project)
	require.Len(t, theirs.Untracked, 1)
	assert.Equal(t, "up-a", theirs.Untracked[0].UploadID)
	assert.Equal(t, `entry "a" (project "p", under "`+testLocation+`", where none of its upload is stored: moved) may stand for part of it, `+
		`and stays open, so a run of project "q" doesn't adopt it: budget reconcile "p" --adopt opens it there`, theirs.Untracked[0].Reason)
}

// TestPlanReconcile_AnotherCopysEntryOwnsTheUpload: "up-a" is q's, its
// entry "b" recorded at s3://n/x, where it is stored; another copy of it is
// under movedTo, p's location, which no entry stands for. A run of p with
// --adopt doesn't adopt it, naming q's run, which does (#1969 review, round
// 4: round 3 named "--adopt --project q", which isn't a flag).
func TestPlanReconcile_AnotherCopysEntryOwnsTheUpload(t *testing.T) {
	const n = "s3://n/x"
	b := locatedEntry("b", "q", config.StorageClassStandard, gib, gib, 1)
	b.UploadID, b.Location = "up-a", n
	c := locatedEntry("c", "p", config.StorageClassStandard, gib, gib, 1)
	c.Location = movedTo
	listings := []ReconcileListing{
		listingAt(n, map[string]ListedUpload{"up-a": storedUpload(dataIn("STANDARD", gib, 1))}),
		listingAt(movedTo, map[string]ListedUpload{"up-a": storedUpload(dataIn("STANDARD", gib, 1)), "up-c": storedUpload(dataIn("STANDARD", gib, 1))}),
	}
	_, mine := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, b, c)
	assert.Empty(t, mine.Changes)
	require.Len(t, mine.Untracked, 1)
	assert.Equal(t, `its upload's open entries (project "q", under "`+n+`") stand for another copy of it, and may stand for this one, `+
		`so a run of project "p" doesn't adopt it: budget reconcile "q" --adopt opens it there`, mine.Untracked[0].Reason)

	_, unscoped := planOf(t, ReconcileRequest{Listings: listings}, b, c)
	require.Len(t, unscoped.Untracked, 1)
	assert.Equal(t, `no open entry stands for it; budget reconcile "q" --adopt opens it there`, unscoped.Untracked[0].Reason)

	_, theirs := planOf(t, ReconcileRequest{Project: "q", Adopt: true, Listings: listings}, b, c)
	require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(theirs))
	assert.Equal(t, movedTo, theirs.Changes[0].Location)
	assert.Equal(t, "q", theirs.Changes[0].Project)
}

// TestPlanReconcile_AnUploadSharedByTwoProjectsIsAdoptedByClass: "up-a"
// has an entry in p (STANDARD) and one in q (GLACIER) at testLocation,
// where none of it is stored, and 3 GiB of STANDARD, more than they count,
// is under movedTo. By its class it is p's: p's run moves "a", adopting all
// of it, and q's books nothing, since none of it is in q's class, and says
// why. A run of every project names p's run as the one that adopts it.
// Before, either project's run adopted it, since whose it is couldn't be
// told (#1969 review, round 4), so q's run could book p's STANDARD data to
// q (#1979 review, round 2).
func TestPlanReconcile_AnUploadSharedByTwoProjectsIsAdoptedByClass(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	g := locatedEntry("g", "q", config.StorageClassGlacier, gib, gib, 1)
	g.UploadID = "up-a"
	c := locatedEntry("c", "p", config.StorageClassStandard, gib, gib, 1)
	c.Location = movedTo
	listings := []ReconcileListing{
		listingAt(testLocation, map[string]ListedUpload{}),
		listingAt(movedTo, map[string]ListedUpload{"up-a": storedUpload(dataIn("STANDARD", 3*gib, 3)), "up-c": storedUpload(dataIn("STANDARD", gib, 1))}),
	}
	_, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a, g, c)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
	assert.Equal(t, "a", rep.Changes[0].EntryID, "its own entry closed")
	assert.Equal(t, "p", rep.Changes[1].Project)
	assert.Equal(t, 3*gib, rep.Changes[1].ToBytes)

	_, theirs := planOf(t, ReconcileRequest{Project: "q", Adopt: true, Listings: listings}, a, g, c)
	assert.Empty(t, theirs.Changes)
	require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(theirs))
	assert.Contains(t, theirs.Skipped[0].Reason, `none of its data there is in "GLACIER", the class of entry "g", so which of it is project "q"'s can't be told`)

	_, every := planOf(t, ReconcileRequest{Listings: listings}, a, g, c)
	require.Len(t, every.Untracked, 1)
	assert.Contains(t, every.Untracked[0].Reason, `budget reconcile "p" --adopt adopts it, and closes the moved entries`)
}

// TestPlanReconcile_AnAmbiguousEntryDoesntHideMoreThanItCounts is the
// #1969 review's round-4 N2: "a" counts the GiB of "up-a" at testLocation,
// and a 10 GiB copy is under movedTo; "u0", with no location, is ambiguous
// between them. It may stand for the copy, but counts 1 GiB of it, so the
// copy is reported untracked, naming it, and --adopt opens it beside it,
// which errs high. Before, an open entry with no location hid its upload's
// data everywhere: 2 GiB counted for 11 GiB stored, for good. A copy it
// counts at least, class by class, it stands for, and isn't adopted.
func TestPlanReconcile_AnAmbiguousEntryDoesntHideMoreThanItCounts(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	u0 := siblingOf("u0", "p", config.StorageClassStandard)
	c := locatedEntry("c", "p", config.StorageClassStandard, gib, gib, 1)
	c.Location = movedTo
	listed := func(copyOf map[string]ListedClass) []ReconcileListing {
		return []ReconcileListing{
			listingAt(testLocation, map[string]ListedUpload{"up-a": storedUpload(dataIn("STANDARD", gib, 1))}),
			listingAt(movedTo, map[string]ListedUpload{"up-a": storedUpload(copyOf), "up-c": storedUpload(dataIn("STANDARD", gib, 1))}),
		}
	}
	const named = `entry "u0" (project "p", with no location, matched to no one location) may stand for part of it, and stays open`
	for name, copyOf := range map[string]map[string]ListedClass{
		"more bytes":    dataIn("STANDARD", 10*gib, 1),
		"more objects":  dataIn("STANDARD", gib, 10),
		"another class": dataIn("GLACIER", gib, 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, rep := planOf(t, ReconcileRequest{Listings: listed(copyOf)}, a, u0, c)
			assert.Equal(t, []ReconcileCode{ReconcileAmbiguous}, skipCodes(rep))
			require.Len(t, rep.Untracked, 1)
			x := rep.Untracked[0]
			assert.Equal(t, movedTo, x.Location)
			assert.Equal(t, "up-a", x.UploadID)
			assert.Equal(t, "no open entry stands for all of it: "+named+`; budget reconcile "p" --adopt opens entries for it beside them, which errs high`, x.Reason)

			out, adopted := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listed(copyOf)}, a, u0, c)
			require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(adopted))
			assert.Equal(t, `data no open entry stood for in full, adopted into project "p": `+named+`, so part of it may be counted twice, which errs high`,
				adopted.Changes[0].Detail)
			assert.Empty(t, entryByID(t, out, "u0").Closes, "it stays open")
			assert.Equal(t, reconcileAt, entryByID(t, out, adopted.Changes[0].EntryID).Start,
				"from the snapshot, not its earliest object's LastModified: entries of its upload count its past elsewhere (#3011)")
		})
	}
	t.Run("a copy it counts", func(t *testing.T) {
		_, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listed(dataIn("STANDARD", gib, 1))}, a, u0, c)
		assert.Empty(t, rep.Changes)
		assert.Empty(t, rep.Untracked)
	})
}

// TestPlanReconcile_AMovedEntryOwnsTheDataItMayStandFor: "up-a"'s entry
// "a", p's, is recorded at testLocation, where none of it is stored, and
// q's entry "b" at s3://n/x, where its GiB is; more than "a" counts is
// under movedTo. The entry that may stand for that copy is "a", so p's run
// adopts it, and q's doesn't, though q has an entry of the upload too
// (#1969 review, round 4).
func TestPlanReconcile_AMovedEntryOwnsTheDataItMayStandFor(t *testing.T) {
	const n = "s3://n/x"
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	b := locatedEntry("b", "q", config.StorageClassStandard, gib, gib, 1)
	b.UploadID, b.Location = "up-a", n
	c := locatedEntry("c", "p", config.StorageClassStandard, gib, gib, 1)
	c.Location = movedTo
	listings := []ReconcileListing{
		listingAt(testLocation, map[string]ListedUpload{}),
		listingAt(n, map[string]ListedUpload{"up-a": storedUpload(dataIn("STANDARD", gib, 1))}),
		listingAt(movedTo, map[string]ListedUpload{"up-a": storedUpload(dataIn("STANDARD", 2*gib, 2)), "up-c": storedUpload(dataIn("STANDARD", gib, 1))}),
	}
	_, theirs := planOf(t, ReconcileRequest{Project: "q", Adopt: true, Listings: listings}, a, b, c)
	assert.Empty(t, theirs.Changes)
	assert.Empty(t, theirs.Untracked, "p's data under p's location isn't q's to report")

	_, mine := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a, b, c)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(mine))
	assert.Equal(t, "a", mine.Changes[0].EntryID)
	assert.Equal(t, movedTo, mine.Changes[1].Location)
}

// TestPlanReconcile_AnUnlistedLocationClosesNothingAsGone: a run of p that
// S3 denied listing s3://q/x, where only q's entries are recorded, closes
// none of p's entries as gone, or bucket_gone, since their upload may have
// been moved there: they stay open as unlisted, naming the location and
// what lets a run list it (#1969 review, round 4; its nit: a --location
// adds nothing to a run that lists every location). What a listing shows
// is still reconciled: an entry whose size changed is corrected.
func TestPlanReconcile_AnUnlistedLocationClosesNothingAsGone(t *testing.T) {
	const q = "s3://q/x"
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	z := locatedEntry("z", "p", config.StorageClassStandard, gib, gib, 1)
	why := `none of its upload's objects is stored under "` + testLocation + `", but S3 denied listing "` + q +
		`", where only other projects' entries are recorded, and its upload may have been moved there; ` +
		`it stays open until a run that can list it checks there: grant these credentials s3:ListBucket on bucket "q", ` +
		`or run reconcile as an identity that has it`
	listed := []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-z": storedUpload(dataIn("STANDARD", 2*gib, 2))})}
	out, rep := planOf(t, ReconcileRequest{Project: "p", Listings: listed, Unlisted: []string{q + "/"}}, a, z)
	assert.Equal(t, []ReconcileCode{ReconcileResized}, codesOf(rep))
	require.Equal(t, []ReconcileCode{ReconcileUnlisted}, skipCodes(rep))
	assert.Equal(t, "a", rep.Skipped[0].EntryID)
	assert.Equal(t, why, rep.Skipped[0].Reason)
	assert.Empty(t, entryByID(t, out, "a").Closes)
	assert.Contains(t, rep.Listed, ReconcileListed{Location: q, Denied: true})

	missing := []ReconcileListing{{Location: testLocation, Region: "us-east-1", BucketMissing: true}}
	_, gone := planOf(t, ReconcileRequest{Project: "p", Listings: missing, BucketsGone: []string{"b"}, Unlisted: []string{q}}, a)
	assert.Empty(t, gone.Changes)
	require.Equal(t, []ReconcileCode{ReconcileUnlisted}, skipCodes(gone))
	assert.Contains(t, gone.Skipped[0].Reason, `bucket "b" is gone, as S3 answered and you confirmed (--bucket-gone), but S3 denied listing "`+q+`"`)

	for name, req := range map[string]ReconcileRequest{
		"a run of every project": {At: reconcileAt, Listings: listed, Unlisted: []string{q}},
		"listed and not":         {At: reconcileAt, Project: "p", Listings: listed, Unlisted: []string{testLocation}},
		"not a location":         {At: reconcileAt, Project: "p", Listings: listed, Unlisted: []string{"q/x"}},
	} {
		_, _, err := planReconcile(AccrualLedger{Entries: []AccrualEntry{a}}, req, testOpen, nil)
		assert.Error(t, err, name)
	}
}
