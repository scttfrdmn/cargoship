package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #1979: S3 has no move. A move made outside CargoShip copies the objects
// to the new location and deletes them at the old one, so S3 bills the rest
// of the old objects' minimum storage duration as early deletion, and a
// fresh minimum for the copies. A run with --adopt that finds an upload
// moved (ReconcileMoved) closes its entries at the snapshot (moved_closed)
// and adopts the data where it is now (moved_opened), as S3 bills it.
// Before, the entries stayed open as moved for good, never re-priced, at
// their recorded location's region.

// movedRegion is the region of the location the tests' upload was moved to.
const movedRegion = "us-west-2"

// movedTo1979 is testLocation, listing nothing of "up-a", and movedTo, in
// movedRegion, listing there.
func movedTo1979(there map[string]ListedClass) []ReconcileListing {
	return []ReconcileListing{
		listingAt(testLocation, map[string]ListedUpload{}),
		{Location: movedTo, Region: movedRegion, Uploads: map[string]ListedUpload{"up-a": storedUpload(there)}},
	}
}

// movedOpened is the entries out opened for "up-a" under movedTo.
func movedOpened(out AccrualLedger) []AccrualEntry {
	var opened []AccrualEntry
	for _, e := range out.Entries {
		if e.Origin == AccrualReconciled && e.UploadID == "up-a" && e.Location == movedTo {
			opened = append(opened, e)
		}
	}
	return opened
}

// TestPlanReconcile_AnAdoptRunMovesAMovedUpload: "a", 1 GiB of GLACIER_IR
// in project p, is recorded at testLocation, where none of "up-a" is
// stored; it is under movedTo, which no open entry of it is recorded under,
// copied there 30 days before the snapshot. A run of p with --adopt closes
// "a" when the move ended and adopts the data there into p from the copy,
// at movedTo's region, whether "a" counts it (covered) or not. Over the 90
// days from the snapshot, the ledger then counts what S3 bills: "a"'s
// 90-day minimum, or its storage to the copy where that is longer, and the
// copy's from when it was made (#1979 review, round 2). Before, within
// "a"'s minimum, the ledger counted 90 days less: "a" stayed open, and the
// copy wasn't adopted when "a" counted it.
func TestPlanReconcile_AnAdoptRunMovesAMovedUpload(t *testing.T) {
	horizon := reconcileAt.AddDate(0, 0, 90)
	copied := reconcileAt.AddDate(0, 0, -30)
	for _, tc := range []struct {
		name  string
		start time.Time
		there map[string]ListedClass
	}{
		{"covered, within its minimum", recordedAt, dataIn("GLACIER_IR", gib, 1)},
		{"covered, past its minimum", day(2026, 9, 1), dataIn("GLACIER_IR", gib, 1)},
		{"uncovered, within its minimum", recordedAt, dataIn("GLACIER_IR", 2*gib, 2)},
		{"uncovered, past its minimum", day(2026, 9, 1), dataIn("GLACIER_IR", 2*gib, 2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
			a.Start, a.AccrueFrom = tc.start, tc.start
			listings := movedTo1979(tc.there)
			listings[1].Uploads["up-a"] = ListedUpload{Data: datedAt(tc.there, copied, copied), Manifest: true, Newest: copied}
			out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a)
			require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
			assert.Empty(t, rep.Skipped)
			assert.Empty(t, rep.Untracked)

			closed := rep.Changes[0]
			assert.Equal(t, "a", closed.EntryID)
			assert.Equal(t, testLocation, closed.Location)
			assert.Equal(t, copied, closed.At)
			assert.Equal(t, `its upload is stored under "`+movedTo+`", not under "`+testLocation+`", where it is recorded: moved there, `+
				`which S3 bills as a copy there and a delete here: it is closed when the move ended, as the last of its upload's data stored there `+
				`in the classes adopted dates it, `+
				`or when a later snapshot saw it here, with the rest of its minimum, and the data there adopted into project "p" (moved_opened)`,
				closed.Detail)
			closedA := entryByID(t, out, "a")
			at, ok := closedA.ClosedAt()
			require.True(t, ok, "a is closed")
			assert.Equal(t, copied, at)
			if a.minimumEnd().After(copied) {
				assert.Positive(t, closed.EarlyDeletion.ListCost, "the rest of a's minimum is booked")
			} else {
				assert.Zero(t, closed.EarlyDeletion.ListCost, "a's minimum has passed")
			}

			opened := movedOpened(out)
			require.Len(t, opened, 1)
			o := opened[0]
			assert.Equal(t, "p", o.Project)
			assert.Equal(t, config.StorageClassGlacierIR, o.Class)
			assert.Equal(t, tc.there["GLACIER_IR"].Bytes, o.StoredBytes)
			assert.Equal(t, copied, o.Start)
			assert.Equal(t, copied, rep.Changes[1].At)
			assert.Equal(t, movedRegion, o.Region, "priced at the region it is stored in now, as adoption prices it")
			assert.Equal(t, `the data of an upload moved here from "`+testLocation+`", where its entries are closed when the move ended (moved_closed), `+
				`adopted into project "p" from when the first of it in its class was stored here, as S3 bills the copy: the move is counted high `+
				`by at most the dearer of the two rates over it, from the first copy here to the last, and low only if the old copy was deleted `+
				`after the move ended, and after every snapshot that saw it`, rep.Changes[1].Detail)

			want := a.monthly(gib, 1).Times(storageMonths(tc.start, latest(copied, a.minimumEnd()))).
				Plus(o.monthly(o.StoredBytes, o.Objects).Times(storageMonths(copied, horizon)))
			got := out.TotalCost(tc.start, horizon).Total()
			assertAmount(t, want.ListCost, want.NetCost, got, "what S3 bills the move")
		})
	}
}

// TestPlanReconcile_AMoveIntoAnotherClass: "a" is 1 GiB of GLACIER_IR at
// testLocation, and "up-a" is in GLACIER and DEEP_ARCHIVE under movedTo, as
// a copy into another class leaves it. The move adopts the data in each
// class it is listed in, each with its class's minimum.
func TestPlanReconcile_AMoveIntoAnotherClass(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	there := map[string]ListedClass{"GLACIER": {Bytes: gib, Objects: 1}, "DEEP_ARCHIVE": {Bytes: 2 * gib, Objects: 2}}
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: movedTo1979(there)}, a)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened, ReconcileMovedOpened}, codesOf(rep))
	opened := movedOpened(out)
	require.Len(t, opened, 2)
	for _, o := range opened {
		switch o.Class {
		case config.StorageClassDeepArchive:
			assert.Equal(t, 2*gib, o.StoredBytes)
			assert.Equal(t, 180, o.MinDays)
		case config.StorageClassGlacier:
			assert.Equal(t, gib, o.StoredBytes)
			assert.Equal(t, 90, o.MinDays)
		default:
			t.Errorf("an entry opened in %s", o.Class)
		}
		assert.Equal(t, movedRegion, o.Region)
	}
}

// TestPlanReconcile_AMoveClosesItsLooseEntries: in movedListings(), "a"
// (STANDARD, at testLocation) and "b" (GLACIER, with no location, so
// ambiguous between testLocation and movedTo) count "up-a" at movedTo
// together. A move that closed "a" alone would adopt the GLACIER GiB beside
// "b", which the next run would find shared_class at movedTo, counted twice
// for good. So the move closes "b" too, when the move ended, with the rest
// of its minimum: whatever "b" stood for is gone from testLocation, or is the
// data adopted. It does that only when movedTo is the one location listed
// that holds any of the upload, and every location that may hold it was
// listed; otherwise it closes nothing, and "a" stays moved, its reason
// naming "b" and why.
func TestPlanReconcile_AMoveClosesItsLooseEntries(t *testing.T) {
	t.Run("closed in the move", func(t *testing.T) {
		out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: movedListings()}, movedEntries("p")...)
		require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedClosed, ReconcileMovedOpened, ReconcileMovedOpened}, codesOf(rep))
		assert.Equal(t, "a", rep.Changes[0].EntryID)
		assert.Equal(t, "b", rep.Changes[1].EntryID)
		assert.Equal(t, `it has no location, and its upload, moved, is stored only under "`+movedTo+`", whose data is adopted into project "p" (moved_opened): `+
			`what it stood for is gone from "`+testLocation+`", or is that data, so it is closed when the move ended, with the rest of its minimum`, rep.Changes[1].Detail)
		assert.Equal(t, recordedAt.Add(time.Hour), rep.Changes[1].At, "when the move ended, as the data there dates it (storedUpload)")
		assert.Positive(t, rep.Changes[1].EarlyDeletion.ListCost, "the rest of b's GLACIER minimum is booked")
		for _, id := range []string{"a", "b"} {
			e := entryByID(t, out, id)
			_, ok := e.ClosedAt()
			assert.True(t, ok, "%s is closed", id)
		}
		opened := movedOpened(out)
		require.Len(t, opened, 2, "adopted once")
		var classes []config.StorageClass
		for _, o := range opened {
			classes = append(classes, o.Class)
		}
		assert.ElementsMatch(t, []config.StorageClass{config.StorageClassStandard, config.StorageClassGlacier}, classes)
		assert.Empty(t, rep.Skipped, "b isn't left ambiguous")
		assert.Empty(t, rep.Untracked)
	})
	// held plans req, which closes nothing in a move, and returns the skips
	// by entry.
	held := func(t *testing.T, req ReconcileRequest, entries []AccrualEntry) map[string]ReconcileSkip {
		t.Helper()
		out, rep := planOf(t, req, entries...)
		for _, c := range rep.Changes {
			assert.NotEqual(t, ReconcileMovedClosed, c.Code, "nothing is closed in a move")
			assert.NotEqual(t, ReconcileMovedOpened, c.Code)
		}
		for _, id := range []string{"a", "b"} {
			assert.Empty(t, entryByID(t, out, id).Closes, id)
		}
		skips := map[string]ReconcileSkip{}
		for _, s := range rep.Skipped {
			skips[s.EntryID] = s
		}
		return skips
	}
	heldMoved := func(t *testing.T, skips map[string]ReconcileSkip, why string) {
		t.Helper()
		assert.Equal(t, ReconcileMoved, skips["a"].Code)
		assert.Equal(t, `its upload is stored under "`+movedTo+`", not under "`+testLocation+`", where it is recorded: it may have been moved there, `+
			`so it stays open, counted at its recorded rate, and isn't closed with the data there adopted in its place: `+why, skips["a"].Reason)
	}
	t.Run("a third location listed holds part of it", func(t *testing.T) {
		const n = "s3://n/x"
		d := locatedEntry("d", "p", config.StorageClassStandard, gib, gib, 1)
		d.UploadID, d.Location = "up-a", n
		listings := append(movedListings(), listingAt(n, map[string]ListedUpload{"up-a": storedUpload(dataIn("STANDARD", gib, 1))}))
		skips := held(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, append(movedEntries("p"), d))
		assert.Equal(t, ReconcileAmbiguous, skips["b"].Code)
		heldMoved(t, skips, `entry "b" (project "p", with no location) may stand for part of its upload, which is stored under more than one location listed ("`+
			movedTo+`", "`+n+`"), so it can't be closed in the move`)
	})
	t.Run("a location denied", func(t *testing.T) {
		skips := held(t, ReconcileRequest{Project: "p", Adopt: true, Listings: movedListings(), Unlisted: []string{"s3://q/x"}}, movedEntries("p"))
		assert.Equal(t, ReconcileAmbiguous, skips["b"].Code)
		assert.Equal(t, ReconcileUnlisted, skips["a"].Code)
		assert.Contains(t, skips["a"].Reason, `S3 denied listing "s3://q/x"`)
	})
	t.Run("another project's", func(t *testing.T) {
		entries := movedEntries("p")
		entries[1].Project = "q"
		skips := held(t, ReconcileRequest{Project: "p", Adopt: true, Listings: movedListings()}, entries)
		assert.NotContains(t, skips, "b", "q's entry isn't p's to report")
		heldMoved(t, skips, `entry "b" (project "q", with no location) may stand for part of its upload, and a run of project "p" doesn't change it`)
	})
	t.Run("recorded within --min-age", func(t *testing.T) {
		entries := movedEntries("p")
		entries[1].Start = reconcileAt.Add(-time.Minute)
		entries[1].AccrueFrom = entries[1].Start
		skips := held(t, ReconcileRequest{Project: "p", Adopt: true, Listings: movedListings(), MinAge: DefaultReconcileMinAge}, entries)
		assert.Equal(t, ReconcileAmbiguous, skips["b"].Code)
		heldMoved(t, skips, `entry "b" (project "p", with no location) may stand for part of its upload, and was recorded within 15m0s of the snapshot, `+
			`so the listing may not show all of it yet; reconcile it again later`)
	})
}

// TestPlanReconcile_AMoveWaitsForAnUnlistedLocation: a run of p that S3
// denied listing s3://q/x, where only q's entries are recorded, may not see
// all of "up-a": it may have been moved there too, and "a" may stand for
// it. So "a" isn't closed, and stays open as unlisted, naming the location.
// The data at movedTo is adopted beside it only when "a" counts less than
// it, as before.
func TestPlanReconcile_AMoveWaitsForAnUnlistedLocation(t *testing.T) {
	const q = "s3://q/x"
	for name, tc := range map[string]struct {
		there map[string]ListedClass
		codes []ReconcileCode
	}{
		"covered":   {dataIn("GLACIER_IR", gib, 1), nil},
		"uncovered": {dataIn("GLACIER_IR", 2*gib, 2), []ReconcileCode{ReconcileAdopted}},
	} {
		t.Run(name, func(t *testing.T) {
			a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
			out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: movedTo1979(tc.there), Unlisted: []string{q}}, a)
			assert.Equal(t, tc.codes, codesOf(rep))
			assert.Empty(t, entryByID(t, out, "a").Closes)
			require.Equal(t, []ReconcileCode{ReconcileUnlisted}, skipCodes(rep))
			assert.Equal(t, `its upload is stored under "`+movedTo+`", not under "`+testLocation+`", where it is recorded, but S3 denied listing "`+q+
				`", where only other projects' entries are recorded, and its upload may have been moved there; it stays open until a run that can list it `+
				`checks there: grant these credentials s3:ListBucket on bucket "q", or run reconcile as an identity that has it`, rep.Skipped[0].Reason)
		})
	}
}

// TestPlanReconcile_WithoutAdoptAMoveChangesNothing: without --adopt, the
// confirmation, a moved upload's entries stay open as moved, and nothing
// is adopted; the reason names the run that moves them. That replaces "the
// next run closes as gone", which a scoped run under a denied location never
// did (#1969 review, round 4, L1).
func TestPlanReconcile_WithoutAdoptAMoveChangesNothing(t *testing.T) {
	for name, there := range map[string]map[string]ListedClass{
		"covered":   dataIn("GLACIER_IR", gib, 1),
		"uncovered": dataIn("GLACIER_IR", 2*gib, 2),
	} {
		for _, project := range []string{"", "p"} {
			t.Run(name+", project "+project, func(t *testing.T) {
				a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
				out, rep := planOf(t, ReconcileRequest{Project: project, Listings: movedTo1979(there)}, a)
				assert.Empty(t, rep.Changes)
				assert.Equal(t, []AccrualEntry{a}, out.Entries, "the ledger is as it was")
				require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
				assert.Contains(t, rep.Skipped[0].Reason, `: budget reconcile "p" --adopt closes it and adopts the data there, as S3 bills a move`)
				assert.NotContains(t, rep.Skipped[0].Reason, "next run")
			})
		}
	}
}

// TestPlanReconcile_AMoveWaitsForTheDataThere: the data at movedTo has no
// final manifest, or was stored within --min-age of the snapshot, so it
// isn't adopted; "a" isn't closed either, which would leave the upload
// uncounted, and stays moved, its reason naming why.
func TestPlanReconcile_AMoveWaitsForTheDataThere(t *testing.T) {
	for name, tc := range map[string]struct {
		u   ListedUpload
		why string
	}{
		"no final manifest": {ListedUpload{Data: dataIn("GLACIER_IR", gib, 1), Newest: recordedAt},
			"it has no final manifest: an upload still running, or interrupted, records itself when it completes"},
		"stored within --min-age": {ListedUpload{Data: dataIn("GLACIER_IR", gib, 1), Manifest: true, Newest: reconcileAt.Add(-time.Minute)},
			"it was stored within 15m0s of the snapshot, and its upload may be recording it now; reconcile it again later"},
	} {
		t.Run(name, func(t *testing.T) {
			a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
			listings := movedTo1979(nil)
			listings[1].Uploads["up-a"] = tc.u
			out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings, MinAge: DefaultReconcileMinAge}, a)
			assert.Empty(t, rep.Changes)
			assert.Empty(t, entryByID(t, out, "a").Closes)
			require.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
			assert.Equal(t, `its upload is stored under "`+movedTo+`", not under "`+testLocation+`", where it is recorded: it may have been moved there, `+
				`so it stays open, counted at its recorded rate, and isn't closed with the data there adopted in its place: `+
				`the data under "`+movedTo+`" isn't adopted: `+tc.why, rep.Skipped[0].Reason)
			assert.Empty(t, rep.Untracked, "a counts the data there")
		})
	}
}
