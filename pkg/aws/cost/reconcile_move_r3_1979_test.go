package cost

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// #1979 review, round 3. A copy made by S3 Replication, or Batch
// Replication, keeps the LastModified of what it copies, so round 2 dated a
// replicated move at the upload: the old copy's storage, and the new one's,
// booked from the upload's age, -91% to +80% of what S3 bills. Reconcile
// books nothing of such a move, on any run, until --moved-at dates it (F1,
// decision (A)). A move is dated by the classes it adopts alone (F2), and
// where the upload's entries are in more than one project, the data in a
// class none of its entries there is in goes to the project its entries
// may stand for, its loose entries included, on every path (F3).

// replicaOf is "up-a"'s data, written from first to last at testLocation and
// replicated to movedTo, keeping those times.
func replicaOf(data map[string]ListedClass, first, last time.Time) []ReconcileListing {
	return movedFrom(movedUploadAt(data, first, last))
}

// assertReplica asserts that rep books nothing of the move of entry before,
// which stays open as it was, replica, at its recorded rate, and that the
// data at movedTo is reported replica, not adopted, in data's classes.
func assertReplica(t *testing.T, out AccrualLedger, rep ReconcileReport, before AccrualEntry, data map[string]ListedClass) {
	t.Helper()
	for _, c := range rep.Changes {
		assert.NotContains(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened, ReconcileGone, ReconcileAdopted,
			ReconcileClassOpened, ReconcileResized, ReconcileRepriced}, c.Code, "nothing of the move is booked: %+v", c)
	}
	id := before.ID
	e := entryByID(t, out, id)
	assert.Equal(t, before.Closes, e.Closes, "%s stays open, uncorrected", id)
	assert.Equal(t, before.Repricings, e.Repricings, "%s isn't re-priced", id)
	assert.Equal(t, before.Rate, e.Rate, "%s is counted at its recorded rate", id)
	assert.Empty(t, movedOpened(out), "nothing is opened at %s", movedTo)
	s := skipOf(rep, id)
	require.NotNil(t, s, "%s is reported", id)
	assert.Equal(t, ReconcileReplica, s.Code)
	assert.Contains(t, s.Reason, "it stays open, counted at its recorded rate where it is recorded, and the data there isn't adopted, on this run or any later one")
	assert.Contains(t, s.Reason, "a copy made by S3 Replication keeps the LastModified of what it copies")
	assert.Contains(t, s.Reason, "--moved-at up-a=TIME, TIME being when the copy there was made, books the move then")
	var got []ReconcileUntrackedData
	for _, u := range rep.Untracked {
		if u.Location == movedTo {
			got = append(got, u)
		}
	}
	require.Len(t, got, 1, "the data at %s is reported", movedTo)
	assert.Equal(t, ReconcileReplica, got[0].Code)
	assert.Equal(t, data, undated(got[0].Data))
	assert.Contains(t, got[0].Reason, "it isn't adopted, on this run or any later one, until a run with --adopt dates the move (--moved-at up-a=TIME)")
}

// TestPlanReconcile_AReplicatedMoveBooksNothing (F1): "a", GLACIER_IR at
// testLocation, recorded 40 days before the snapshot a minute after its
// object was written, was replicated to movedTo, and deleted here. The copy
// there keeps the object's LastModified, so its listing can't date the move.
// No run books any of it: a run of p with --adopt, one without, and one of
// every project each leave "a" open at its recorded rate, replica, and
// report the data there replica, not adopted, whether "a" counts it or not
// (a replication rule into STANDARD_IA). So does each later run, at a new
// price: "a" isn't re-priced, closed as gone, or moved, and the data there
// isn't opened. Round 2 closed "a", and opened the copy, at the upload.
func TestPlanReconcile_AReplicatedMoveBooksNothing(t *testing.T) {
	recorded := daysBefore(40)
	written := recorded.Add(-time.Minute)
	for _, class := range []string{"GLACIER_IR", "STANDARD_IA"} {
		t.Run(fmt.Sprintf("replicated into %s", class), func(t *testing.T) {
			a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
			a.Start, a.AccrueFrom = recorded, recorded
			data := dataIn(class, gib, 1)
			listings := replicaOf(data, written, written)
			l := AccrualLedger{Entries: []AccrualEntry{a}}
			for _, run := range []ReconcileRequest{{Project: "p", Adopt: true}, {Project: "p"}, {}} {
				t.Run(fmt.Sprintf("a run of project %q, adopt %v, then another", run.Project, run.Adopt), func(t *testing.T) {
					run.Listings = listings
					out, rep := planOf(t, run, l.Entries...)
					assertReplica(t, out, rep, a, data)

					run.At = reconcileAt.Add(24 * time.Hour)
					later, rep := planPriced(t, out, run, repricer(1.5))
					assertReplica(t, later, rep, a, data)
				})
			}
		})
	}
}

// TestPlanReconcile_AReplicaIsToldByWhenItsDataWasWritten (F1): a move is
// taken for one made by S3 Replication when the earliest LastModified of
// the data it adopts is no later than the latest the ledger knows its
// entries' data was written: each entry's Start, recorded once its data is
// stored, or a later correction that found more stored. A copy made after
// that is dated by its listing, even a minute after the source's newest
// object; a re-pricing, or a correction that found less, saw nothing
// written, so it doesn't make one a replica.
func TestPlanReconcile_AReplicaIsToldByWhenItsDataWasWritten(t *testing.T) {
	both := map[string]ListedClass{"STANDARD": {Bytes: gib, Objects: 1}, "GLACIER_IR": {Bytes: gib, Objects: 1}}
	twoStarts := func(t *testing.T) (AccrualEntry, AccrualEntry) {
		t.Helper()
		a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
		a.Start, a.AccrueFrom = daysBefore(60), daysBefore(60)
		b := locatedEntry("b", "p", config.StorageClassGlacierIR, gib, gib, 1)
		b.UploadID = "up-a"
		b.Start, b.AccrueFrom = daysBefore(40), daysBefore(40)
		return a, b
	}
	t.Run("a replica of objects written after its entry was recorded, which a correction found", func(t *testing.T) {
		// "a" was recorded 60 days before the snapshot; 50 days before, a
		// correction found its upload's data grown to 2 GiB, rewritten 52
		// days before, which is what was replicated.
		a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
		a.Start, a.AccrueFrom = daysBefore(60), daysBefore(60)
		a.Closes = []AccrualClose{{ID: "grew", At: daysBefore(50), RemainingBytes: 2 * gib, RemainingObjects: 2, Reason: CloseReconcile}}
		data := dataIn("GLACIER_IR", 2*gib, 2)
		out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: replicaOf(data, daysBefore(52), daysBefore(52))}, a)
		assertReplica(t, out, rep, a, data)
	})
	t.Run("entries recorded at different times, whose latest Start dates the data written", func(t *testing.T) {
		a, b := twoStarts(t)
		out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: replicaOf(both, daysBefore(50), daysBefore(45))}, a, b)
		assertReplica(t, out, rep, a, both)
		assert.Equal(t, ReconcileReplica, skipOf(rep, "b").Code)
		assert.Empty(t, entryByID(t, out, "b").Closes)
	})
	for name, seen := range map[string]func(b *AccrualEntry){
		"a re-pricing": func(b *AccrualEntry) {
			rate := b.Rate
			rate.Source = RateLive
			b.Repricings = []AccrualRepricing{{ID: "seen", At: daysBefore(20), Rate: rate}}
		},
		"a correction that found less": func(b *AccrualEntry) {
			b.Objects, b.RawBytes, b.StoredBytes = 2, 2*gib, 2*gib
			b.Closes = []AccrualClose{{ID: "seen", At: daysBefore(20), StoredBytes: gib, Objects: 1,
				RemainingBytes: gib, RemainingObjects: 1, Reason: CloseReconcile}}
		},
	} {
		t.Run(name+" after a copy made by hand isn't data written", func(t *testing.T) {
			a, b := twoStarts(t)
			seen(&b)
			out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: replicaOf(both, daysBefore(30), daysBefore(30))}, a, b)
			require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedClosed, ReconcileMovedOpened, ReconcileMovedOpened}, codesOf(rep))
			assert.Equal(t, daysBefore(30), rep.Changes[0].At, "a closed when the move ended")
			assert.Equal(t, daysBefore(20), rep.Changes[1].At, "b closed where a later snapshot saw it")
			for _, o := range movedOpened(out) {
				assert.Equal(t, daysBefore(30), o.Start, "%s opened from the copy", o.Class)
			}
		})
	}
	t.Run("by the classes the move adopts alone", func(t *testing.T) {
		// p's "a" (STANDARD) and q's "q1" (GLACIER), recorded 100 days
		// before the snapshot: p copied its share by hand 60 days before,
		// and q replicated its own. p's move is dated by its listing; q's is
		// a replica.
		entries := twoProjectsAt()
		for i := range entries {
			entries[i].Start, entries[i].AccrueFrom = daysBefore(100), daysBefore(100)
		}
		data := map[string]ListedClass{
			"STANDARD": {Bytes: gib, Objects: 1, Oldest: daysBefore(60), Newest: daysBefore(60)},
			"GLACIER":  {Bytes: gib, Objects: 1, Oldest: daysBefore(101), Newest: daysBefore(101)},
		}
		listings := movedFrom(ListedUpload{Data: data, Manifest: true, Newest: daysBefore(60)})
		out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, entries...)
		require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
		assert.Equal(t, daysBefore(60), rep.Changes[0].At)

		_, rep, err := planReconcile(out, ReconcileRequest{Project: "q", Adopt: true, At: reconcileAt.Add(24 * time.Hour), Listings: listings}, testOpen, nil)
		require.NoError(t, err)
		assert.Empty(t, rep.Changes)
		require.Equal(t, []ReconcileCode{ReconcileReplica}, skipCodes(rep))
		assert.Equal(t, "q1", rep.Skipped[0].EntryID)
	})
	t.Run("a copy made by hand a minute after the source's newest object", func(t *testing.T) {
		newest := daysBefore(40)
		a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
		a.Start, a.AccrueFrom = newest.Add(10*time.Second), newest.Add(10*time.Second)
		copied := newest.Add(time.Minute)
		out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: replicaOf(dataIn("GLACIER_IR", gib, 1), copied, copied)}, a)
		require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
		assert.Equal(t, copied, rep.Changes[0].At, "closed when the copy was made")
		o := movedOpened(out)
		require.Len(t, o, 1)
		assert.Equal(t, copied, o[0].Start, "opened from the copy")
	})
}

// replicatedA is "a", GLACIER_IR at testLocation, recorded 40 days before the
// snapshot, and its upload replicated to movedTo.
func replicatedA() (AccrualEntry, []ReconcileListing) {
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	a.Start, a.AccrueFrom = daysBefore(40), daysBefore(40)
	written := daysBefore(40).Add(-time.Minute)
	return a, replicaOf(dataIn("GLACIER_IR", gib, 1), written, written)
}

// TestPlanReconcile_MovedAtDatesAReplicatedMove (F1): --moved-at UPLOAD=TIME
// books a move made by S3 Replication as S3 bills it, TIME being when the
// copy at movedTo was made: the data there is opened from TIME, and "a" is
// closed then, or where a later snapshot saw it, with the rest of its
// minimum. TIME may be from when "a" was recorded to the snapshot.
func TestPlanReconcile_MovedAtDatesAReplicatedMove(t *testing.T) {
	horizon := reconcileAt.AddDate(1, 0, 0)
	for _, tc := range []struct {
		name   string
		at     time.Time
		seen   time.Time // a re-pricing of "a"; zero for none
		closed time.Time
	}{
		{name: "30 days before the snapshot", at: daysBefore(30), closed: daysBefore(30)},
		{name: "seen by a later snapshot", at: daysBefore(30), seen: daysBefore(20), closed: daysBefore(20)},
		{name: "when a was recorded", at: daysBefore(40), closed: daysBefore(40)},
		{name: "at the snapshot", at: reconcileAt, closed: reconcileAt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, listings := replicatedA()
			if !tc.seen.IsZero() {
				rate := a.Rate
				rate.Source = RateLive
				a.Repricings = []AccrualRepricing{{ID: "seen", At: tc.seen, Rate: rate}}
			}
			req := ReconcileRequest{Project: "p", Adopt: true, Listings: listings, MovedAt: map[string]time.Time{"up-a": tc.at}}
			out, rep := planOf(t, req, a)
			require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
			assert.Equal(t, tc.closed, rep.Changes[0].At, "closed when the copy was made, or when a later snapshot saw it")
			assert.Contains(t, rep.Changes[0].Detail, "closed when the copy there was made, as --moved-at dates it")
			assert.Equal(t, tc.at, rep.Changes[1].At)
			assert.Contains(t, rep.Changes[1].Detail, "moved here by S3 Replication")
			assert.Contains(t, rep.Changes[1].Detail, "the old copy's cost after then, past the last snapshot that saw it, isn't booked")
			assert.Empty(t, rep.Untracked)
			o := movedOpened(out)
			require.Len(t, o, 1)
			assert.Equal(t, tc.at, o[0].Start, "opened from the copy, as --moved-at dates it")

			s3 := a.monthly(gib, 1).Times(storageMonths(a.Start, latest(tc.closed, a.minimumEnd()))).
				Plus(o[0].monthly(gib, 1).Times(storageMonths(tc.at, latest(horizon, o[0].minimumEnd()))))
			assertAmount(t, s3.ListCost, s3.NetCost, out.TotalCost(a.Start, horizon).Total(), "what S3 bills the move")
		})
	}
}

// TestPlanReconcile_MovedAtIsRefused (F1): --moved-at that this run can't
// book as it says changes nothing, and the error (ErrMovedAt, exit 2) says
// why: a TIME before the latest of the entries the move closes was
// recorded, or after the snapshot; a move its listing dates, not one made
// by S3 Replication; an upload with no move to book; a move that can't be
// booked for another reason; or a run without --adopt.
func TestPlanReconcile_MovedAtIsRefused(t *testing.T) {
	a, listings := replicatedA()
	copied := movedFrom(movedUploadAt(dataIn("GLACIER_IR", gib, 1), daysBefore(30), daysBefore(30)))
	unmanifested := movedFrom(ListedUpload{Data: datedAt(dataIn("GLACIER_IR", gib, 1), daysBefore(41), daysBefore(41)), Newest: daysBefore(41)})
	// "b", STANDARD of the same upload, recorded 20 days before the
	// snapshot, replicated with "a".
	b := locatedEntry("b", "p", config.StorageClassStandard, gib, gib, 1)
	b.UploadID, b.Start, b.AccrueFrom = "up-a", daysBefore(20), daysBefore(20)
	both := map[string]ListedClass{"STANDARD": {Bytes: gib, Objects: 1}, "GLACIER_IR": {Bytes: gib, Objects: 1}}
	for _, tc := range []struct {
		name     string
		entries  []AccrualEntry // a alone when nil
		req      ReconcileRequest
		contains string
	}{
		{name: "before a was recorded", req: ReconcileRequest{Project: "p", Adopt: true, Listings: listings,
			MovedAt: map[string]time.Time{"up-a": daysBefore(40).Add(-time.Second)}}, contains: "when the latest of the entries the move closes was recorded"},
		{name: "before the later of two entries was recorded", entries: []AccrualEntry{a, b}, req: ReconcileRequest{Project: "p", Adopt: true,
			Listings: replicaOf(both, daysBefore(41), daysBefore(21)), MovedAt: map[string]time.Time{"up-a": daysBefore(30)}},
			contains: "it isn't between " + daysBefore(20).Format(time.RFC3339) + ", when the latest of the entries the move closes was recorded"},
		{name: "after the snapshot", req: ReconcileRequest{Project: "p", Adopt: true, Listings: listings,
			MovedAt: map[string]time.Time{"up-a": reconcileAt.Add(time.Second)}}, contains: "the snapshot"},
		{name: "a move its listing dates", req: ReconcileRequest{Project: "p", Adopt: true, Listings: copied,
			MovedAt: map[string]time.Time{"up-a": daysBefore(30)}}, contains: "its move isn't one made by S3 Replication"},
		{name: "an upload with no move", req: ReconcileRequest{Project: "p", Adopt: true, Listings: listings,
			MovedAt: map[string]time.Time{"up-a": daysBefore(30), "up-z": daysBefore(30)}}, contains: `this run finds no move of upload "up-z"`},
		{name: "another project's move", req: ReconcileRequest{Project: "q", Adopt: true, Listings: listings,
			MovedAt: map[string]time.Time{"up-a": daysBefore(30)}}, contains: `this run finds no move of upload "up-a" by project "q"`},
		{name: "a move that can't be booked yet", req: ReconcileRequest{Project: "p", Adopt: true, Listings: unmanifested,
			MovedAt: map[string]time.Time{"up-a": daysBefore(30)}}, contains: "this run doesn't book its move: the data under"},
		{name: "without --adopt", req: ReconcileRequest{Project: "p", Listings: listings,
			MovedAt: map[string]time.Time{"up-a": daysBefore(30)}}, contains: "give --adopt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req
			req.At = reconcileAt
			entries := tc.entries
			if entries == nil {
				entries = []AccrualEntry{a}
			}
			_, _, err := planReconcile(AccrualLedger{Entries: entries}, req, testOpen, nil)
			require.ErrorIs(t, err, ErrMovedAt)
			assert.Contains(t, err.Error(), tc.contains)
		})
	}
}

// TestPlanReconcile_MovedAtBooksOnlyTheUploadsItNames (F1): in one run of p
// with --adopt, "up-a", replicated, is booked from --moved-at; "up-b",
// copied by hand, from its listing; and "up-c", replicated and not named,
// not at all: "c" stays open, replica, and its data there isn't adopted.
func TestPlanReconcile_MovedAtBooksOnlyTheUploadsItNames(t *testing.T) {
	recorded := daysBefore(40)
	written := recorded.Add(-time.Minute)
	var entries []AccrualEntry
	for _, id := range []string{"a", "b", "c"} {
		e := locatedEntry(id, "p", config.StorageClassGlacierIR, gib, gib, 1)
		e.Start, e.AccrueFrom = recorded, recorded
		entries = append(entries, e)
	}
	data := dataIn("GLACIER_IR", gib, 1)
	listings := []ReconcileListing{
		listingAt(testLocation, map[string]ListedUpload{}),
		{Location: movedTo, Region: movedRegion, Uploads: map[string]ListedUpload{
			"up-a": movedUploadAt(data, written, written),
			"up-b": movedUploadAt(data, daysBefore(25), daysBefore(25)),
			"up-c": movedUploadAt(data, written, written),
		}},
	}
	req := ReconcileRequest{Project: "p", Adopt: true, Listings: listings, MovedAt: map[string]time.Time{"up-a": daysBefore(30)}}
	out, rep := planOf(t, req, entries...)
	got := map[string]string{}
	for _, c := range rep.Changes {
		got[c.UploadID+" "+string(c.Code)] = c.At.Format(time.DateOnly)
	}
	assert.Equal(t, map[string]string{
		"up-a moved_closed": daysBefore(30).Format(time.DateOnly), "up-a moved_opened": daysBefore(30).Format(time.DateOnly),
		"up-b moved_closed": daysBefore(25).Format(time.DateOnly), "up-b moved_opened": daysBefore(25).Format(time.DateOnly),
	}, got)
	assert.Empty(t, entryByID(t, out, "c").Closes)
	require.Equal(t, []ReconcileCode{ReconcileReplica}, skipCodes(rep))
	assert.Equal(t, "c", rep.Skipped[0].EntryID)
	require.Len(t, rep.Untracked, 1)
	assert.Equal(t, ReconcileReplica, rep.Untracked[0].Code)
	assert.Equal(t, "up-c", rep.Untracked[0].UploadID)
}

// TestPlanReconcile_AMoveIsDatedByTheClassesItAdopts (F2): "up-a"'s entries
// are p's "a" (STANDARD) and q's "q1" (GLACIER), at testLocation. Each
// project moved its own share to movedTo, p's 60 days before the snapshot
// and q's 10. Each project's run dates its move by its own class: p's
// closes "a" 60 days before, not when q's share was copied, and q's opens
// the GLACIER GiB from its own copy, not p's.
func TestPlanReconcile_AMoveIsDatedByTheClassesItAdopts(t *testing.T) {
	data := map[string]ListedClass{
		"STANDARD": {Bytes: gib, Objects: 1, Oldest: daysBefore(60), Newest: daysBefore(60)},
		"GLACIER":  {Bytes: gib, Objects: 1, Oldest: daysBefore(10), Newest: daysBefore(10)},
	}
	listings := movedFrom(ListedUpload{Data: data, Manifest: true, Newest: daysBefore(10)})
	entries := twoProjectsAt()
	for i := range entries {
		entries[i].Start, entries[i].AccrueFrom = daysBefore(100), daysBefore(100)
	}
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, entries...)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
	assert.Equal(t, daysBefore(60), rep.Changes[0].At, "a closed when p's share was copied")
	assert.Equal(t, daysBefore(60), rep.Changes[1].At, "p's share opened from its copy")

	out, rep, err := planReconcile(out, ReconcileRequest{Project: "q", Adopt: true, At: reconcileAt.Add(24 * time.Hour), Listings: listings}, testOpen, nil)
	require.NoError(t, err)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
	assert.Equal(t, daysBefore(10), rep.Changes[0].At, "q1 closed when q's share was copied")
	assert.Equal(t, daysBefore(10), rep.Changes[1].At, "q's share opened from its copy")
	starts := map[string]time.Time{}
	for _, e := range movedOpened(out) {
		starts[e.Project] = e.Start
	}
	assert.Equal(t, map[string]time.Time{"p": daysBefore(60), "q": daysBefore(10)}, starts)
}

// TestPlanReconcile_AShrunkEntryMayStandForAnotherClass (F2): p's "pm" is
// 2 GiB of GLACIER at movedTo, where a lifecycle rule moved half of it into
// DEEP_ARCHIVE; q's "q1", a GiB of DEEP_ARCHIVE at testLocation, was moved
// there too. The 2 GiB of DEEP_ARCHIVE there may be pm's share or q1's, so
// it is no one project's by its class: p's run neither corrects pm, which
// would leave its GiB to q, nor opens the DEEP_ARCHIVE, and q's run doesn't
// move q1. Both report it mixed_projects. Round 2 took pm, some of whose
// data is in its class there, for one none of which moved, so q's run
// adopted all the DEEP_ARCHIVE into q.
func TestPlanReconcile_AShrunkEntryMayStandForAnotherClass(t *testing.T) {
	copied := daysBefore(30)
	pm := locatedEntry("pm", "p", config.StorageClassGlacier, 2*gib, 2*gib, 2)
	pm.UploadID, pm.Location = "up-a", movedTo
	q1 := locatedEntry("q1", "q", config.StorageClassDeepArchive, gib, gib, 1)
	q1.UploadID = "up-a"
	data := map[string]ListedClass{"GLACIER": {Bytes: gib, Objects: 1}, "DEEP_ARCHIVE": {Bytes: 2 * gib, Objects: 2}}
	listings := movedFrom(movedUploadAt(data, copied, copied))

	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, pm, q1)
	assert.Empty(t, rep.Changes, "pm isn't corrected, and nothing is opened in p")
	assert.Empty(t, entryByID(t, out, "pm").Closes)
	s := skipOf(rep, "pm")
	require.NotNil(t, s)
	assert.Equal(t, ReconcileMixedProjects, s.Code)
	assert.Contains(t, s.Reason, `less of its upload's data here is in "GLACIER" now than it counts, and its upload's data here in "DEEP_ARCHIVE"`)
	require.Len(t, rep.Untracked, 1)
	assert.Equal(t, ReconcileMixedProjects, rep.Untracked[0].Code)
	assert.Equal(t, dataIn("DEEP_ARCHIVE", 2*gib, 2), undated(rep.Untracked[0].Data))

	out, rep = planOf(t, ReconcileRequest{Project: "q", Adopt: true, Listings: listings}, pm, q1)
	assert.Empty(t, rep.Changes, "q1 isn't moved, and nothing is opened in q")
	assert.Empty(t, entryByID(t, out, "q1").Closes)
	s = skipOf(rep, "q1")
	require.NotNil(t, s)
	assert.Equal(t, ReconcileMoved, s.Code)
	assert.Contains(t, s.Reason, `entries of "p", "q" may each stand for its data there in "DEEP_ARCHIVE"`)
}

// TestPlanReconcile_ALooseEntryClaimsItsClass (F3, N4): p's "pa" is a GiB of
// STANDARD at movedTo; q's "x", a GiB of GLACIER of the same upload with no
// location, is under movedTo and s3://n/x, so ambiguous. movedTo's GLACIER
// GiB may be what x stands for, and no p entry is in GLACIER, so it is q's
// by its class: no run opens it into p (class_opened). It is reported,
// naming x and q's run. Round 2 gated that on a moved entry's claim, which
// there is none of, so p's run opened it into p.
func TestPlanReconcile_ALooseEntryClaimsItsClass(t *testing.T) {
	const n = "s3://n/x"
	pa := locatedEntry("pa", "p", config.StorageClassStandard, gib, gib, 1)
	pa.UploadID, pa.Location = "up-a", movedTo
	x := testEntry("x", "q", config.StorageClassGlacier, gib, 1, recordedAt)
	x.UploadID, x.StoredBytes, x.MinDays = "up-a", gib, pricingfallback.MinStorageDays(config.StorageClassGlacier)
	both := map[string]ListedClass{"STANDARD": {Bytes: gib, Objects: 1}, "GLACIER": {Bytes: gib, Objects: 1}}
	listings := []ReconcileListing{
		listingAt(movedTo, map[string]ListedUpload{"up-a": storedUpload(both)}),
		listingAt(n, map[string]ListedUpload{"up-a": storedUpload(dataIn("GLACIER", gib, 1))}),
	}
	for _, run := range []ReconcileRequest{{Project: "p", Adopt: true}, {Project: "p"}, {}} {
		t.Run(fmt.Sprintf("a run of project %q, adopt %v", run.Project, run.Adopt), func(t *testing.T) {
			run.Listings = listings
			out, rep := planOf(t, run, pa, x)
			for _, c := range rep.Changes {
				assert.NotEqual(t, ReconcileClassOpened, c.Code, "the GLACIER GiB isn't opened into p")
				assert.NotEqual(t, ReconcileAdopted, c.Code, "the GLACIER GiB isn't adopted into p")
			}
			assert.Len(t, out.Entries, 2, "nothing is opened")
			var there *ReconcileUntrackedData
			for i := range rep.Untracked {
				if rep.Untracked[i].Location == movedTo {
					there = &rep.Untracked[i]
				}
			}
			require.NotNil(t, there, "the GLACIER GiB at %s is reported", movedTo)
			assert.Equal(t, dataIn("GLACIER", gib, 1), undated(there.Data))
			assert.Contains(t, there.Reason, `entry "x" (project "q"`)
			assert.Contains(t, there.Reason, `budget reconcile "q" --adopt`)
		})
	}
}
