package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #1979 review, round 3, point 3. A run that doesn't list where a
// replicated upload is now can't see it there, so it closes the upload's
// entries as gone. A later run that lists it there doesn't book the copy
// either: its LastModified is the upload's, so it is taken for a copy made
// by S3 Replication of what the closed entries stood for, and nothing is
// booked until --moved-at dates it, at or after their close, since their
// storage is booked to there. Without that, a later run adopted it, or
// opened it in another class beside an entry there, as if it were new.

// goneAt closes e whole at at, as a reconcile that found none of its upload
// stored does.
func goneAt(e AccrualEntry, at time.Time) AccrualEntry {
	e.Closes = append(e.Closes, AccrualClose{ID: "gone-" + e.ID, At: at, Whole: true, Reason: CloseReconcile})
	return e
}

// TestPlanReconcile_AReplicaOfAClosedEntryIsntBooked: "a" was replicated
// to movedTo and deleted here. A run that lists both books nothing
// (replica). A run that lists testLocation alone closes "a" as gone. Each
// later run that lists movedTo again, with --adopt or without, of p or of
// every project, books nothing of the data there, and reports it replica,
// naming --moved-at and its earliest TIME, a's close. --moved-at before it
// is refused; at or after it, the data there is opened once, from TIME, so
// it doesn't overlap a's booked storage; and a run after that changes
// nothing. Before, a run of p with --adopt adopted it at its snapshot.
func TestPlanReconcile_AReplicaOfAClosedEntryIsntBooked(t *testing.T) {
	a, listings := replicatedA()
	data := dataIn("GLACIER_IR", gib, 1)
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a)
	assertReplica(t, out, rep, a, data)

	closed := reconcileAt.Add(24 * time.Hour)
	gone, rep, err := planReconcile(out, ReconcileRequest{Project: "p", Adopt: true, At: closed, Listings: listings[:1]}, testOpen, nil)
	require.NoError(t, err)
	require.Equal(t, []ReconcileCode{ReconcileGone}, codesOf(rep), "movedTo isn't listed")

	next := closed.Add(24 * time.Hour)
	for _, run := range []ReconcileRequest{{Project: "p", Adopt: true}, {Project: "p"}, {}} {
		run.At, run.Listings = next, listings
		later, rep, err := planReconcile(gone, run, testOpen, nil)
		require.NoError(t, err)
		assert.Empty(t, rep.Changes, "project %q, adopt %v: nothing is booked", run.Project, run.Adopt)
		assert.Len(t, later.Entries, 1, "nothing is opened")
		require.Len(t, rep.Untracked, 1)
		x := rep.Untracked[0]
		assert.Equal(t, ReconcileReplica, x.Code)
		assert.Equal(t, movedTo, x.Location)
		assert.Equal(t, data, undated(x.Data))
		assert.Contains(t, x.Reason, "a copy made by S3 Replication keeps the LastModified of what it copies")
		assert.Contains(t, x.Reason, `budget reconcile "p" --adopt --moved-at up-a=TIME`)
		assert.Contains(t, x.Reason, "at or after "+closed.Format(time.RFC3339))
	}

	at := next.Add(24 * time.Hour)
	req := func(moved time.Time) ReconcileRequest {
		return ReconcileRequest{Project: "p", Adopt: true, At: at, Listings: listings, MovedAt: map[string]time.Time{"up-a": moved}}
	}
	_, _, err = planReconcile(gone, req(closed.Add(-time.Hour)), testOpen, nil)
	require.ErrorIs(t, err, ErrMovedAt, "before a's close, which books its storage to there")
	assert.Contains(t, err.Error(), "it isn't between "+closed.Format(time.RFC3339)+`, when project "p"'s entries under`)
	_, _, err = planReconcile(gone, req(at.Add(time.Second)), testOpen, nil)
	require.ErrorIs(t, err, ErrMovedAt, "after the snapshot")

	for _, copied := range []time.Time{closed, closed.Add(time.Hour)} {
		booked, rep, err := planReconcile(gone, req(copied), testOpen, nil)
		require.NoError(t, err)
		require.Equal(t, []ReconcileCode{ReconcileMovedOpened}, codesOf(rep))
		assert.Equal(t, copied, rep.Changes[0].At)
		assert.Contains(t, rep.Changes[0].Detail, "as --moved-at dates it")
		assert.Empty(t, rep.Untracked)
		o := movedOpened(booked)
		require.Len(t, o, 1, "opened once")
		assert.Equal(t, copied, o[0].Start)
		closedA := entryByID(t, booked, "a")
		end, ok := closedA.ClosedAt()
		require.True(t, ok)
		assert.Equal(t, closed, end, "a's close stands")
		assert.Len(t, closedA.Closes, 1)
		assert.False(t, o[0].Start.Before(end), "the copy doesn't overlap a's booked storage")

		_, rep, err = planReconcile(booked, ReconcileRequest{Project: "p", Adopt: true, At: at.Add(24 * time.Hour), Listings: listings}, testOpen, nil)
		require.NoError(t, err)
		assert.Empty(t, rep.Changes, "booked once")
		assert.Empty(t, rep.Untracked)
	}
}

// TestPlanReconcile_AReplicaBesideAnEntryIsntOpenedInItsClass: p's "pm"
// is recorded at movedTo, in STANDARD, all of it there; p's "a", GLACIER_IR
// at testLocation, was closed as gone by a run that didn't list movedTo, to
// which it had been replicated. The GLACIER_IR there isn't pm's, and its
// LastModified is a's, so it isn't opened in its class (class_opened): it
// is reported replica.
func TestPlanReconcile_AReplicaBesideAnEntryIsntOpenedInItsClass(t *testing.T) {
	a, _ := replicatedA()
	a = goneAt(a, daysBefore(10))
	pm := locatedEntry("pm", "p", config.StorageClassStandard, gib, gib, 1)
	pm.UploadID, pm.Location, pm.Start, pm.AccrueFrom = "up-a", movedTo, daysBefore(40), daysBefore(40)
	written := daysBefore(40).Add(-time.Minute)
	both := datedAt(map[string]ListedClass{"STANDARD": {Bytes: gib, Objects: 1}, "GLACIER_IR": {Bytes: gib, Objects: 1}}, written, written)
	listings := movedFrom(ListedUpload{Data: both, Manifest: true, Newest: written})
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a, pm)
	assert.Empty(t, rep.Changes, "pm agrees with its class, and the GLACIER_IR isn't opened")
	assert.Len(t, out.Entries, 2)
	require.Len(t, rep.Untracked, 1)
	assert.Equal(t, ReconcileReplica, rep.Untracked[0].Code)
	assert.Equal(t, dataIn("GLACIER_IR", gib, 1), undated(rep.Untracked[0].Data))
}

// TestPlanReconcile_AClassChangeAfterADatedMoveIsBooked: "a" was replicated
// to movedTo, and the move dated (--moved-at): "a" is closed, and "pm" opened
// there from the copy. A lifecycle rule then moved pm's data into
// DEEP_ARCHIVE, which keeps its LastModified, the upload's. That is pm's
// class change, not a copy of what "a" stood for: none of pm's data is in
// its class now, so its data may be in another class, and it is booked as
// one (class_closed, class_opened).
func TestPlanReconcile_AClassChangeAfterADatedMoveIsBooked(t *testing.T) {
	a, _ := replicatedA()
	a = goneAt(a, daysBefore(30))
	pm := locatedEntry("pm", "p", config.StorageClassGlacierIR, gib, gib, 1)
	pm.UploadID, pm.Location, pm.Start, pm.AccrueFrom = "up-a", movedTo, daysBefore(30), daysBefore(30)
	written := daysBefore(40).Add(-time.Minute)
	listings := movedFrom(movedUploadAt(dataIn("DEEP_ARCHIVE", gib, 1), written, written))
	_, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a, pm)
	assert.Equal(t, []ReconcileCode{ReconcileClassClosed, ReconcileClassOpened}, codesOf(rep))
	assert.Empty(t, rep.Untracked)
}

// TestPlanReconcile_AReplicaOfAnotherProjectsClosedEntries: the closed
// entries a replica at movedTo may be a copy of are q's, or p's and q's in
// one class. A run of p reports it replica, naming q's run, or, for both,
// that whose it is can't be told; its --moved-at is refused. Before, p's run
// adopted it. Where p's and q's were in different classes, each class is
// its project's (TestPlanReconcile_AReplicaOfTwoProjectsIsAttributedByClass,
// round 4, F4).
func TestPlanReconcile_AReplicaOfAnotherProjectsClosedEntries(t *testing.T) {
	written := daysBefore(40).Add(-time.Minute)
	q1 := locatedEntry("q1", "q", config.StorageClassGlacier, gib, gib, 1)
	q1.UploadID, q1.Start, q1.AccrueFrom = "up-a", daysBefore(40), daysBefore(40)
	q1 = goneAt(q1, daysBefore(10))
	q2 := locatedEntry("q2", "q", config.StorageClassGlacierIR, gib, gib, 1)
	q2.UploadID, q2.Start, q2.AccrueFrom = "up-a", daysBefore(40), daysBefore(40)
	q2 = goneAt(q2, daysBefore(10))
	a, _ := replicatedA()
	a = goneAt(a, daysBefore(10))
	for name, tc := range map[string]struct {
		entries  []AccrualEntry
		data     map[string]ListedClass
		contains string
	}{
		"q's": {entries: []AccrualEntry{q1}, data: dataIn("GLACIER", gib, 1), contains: `budget reconcile "q" --adopt --moved-at up-a=TIME`},
		"p's and q's": {entries: []AccrualEntry{a, q2}, data: dataIn("GLACIER_IR", 2*gib, 2),
			contains: `entries of "p", "q" were in "GLACIER_IR", so whose it is can't be told: it isn't adopted into any of them`},
	} {
		t.Run(name, func(t *testing.T) {
			listings := movedFrom(movedUploadAt(tc.data, written, written))
			out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, tc.entries...)
			assert.Empty(t, rep.Changes)
			assert.Len(t, out.Entries, len(tc.entries))
			require.Len(t, rep.Untracked, 1)
			assert.Equal(t, ReconcileReplica, rep.Untracked[0].Code)
			assert.Contains(t, rep.Untracked[0].Reason, tc.contains)

			_, _, err := planReconcile(AccrualLedger{Entries: tc.entries}, ReconcileRequest{Project: "p", Adopt: true, At: reconcileAt, Listings: listings,
				MovedAt: map[string]time.Time{"up-a": daysBefore(5)}}, testOpen, nil)
			require.ErrorIs(t, err, ErrMovedAt)
		})
	}
}

// TestPlanReconcile_DataWhereItsUploadIsStillRecordedIsAdopted: the test
// for a copy of closed entries looks only at entries closed elsewhere, where
// none of the upload's entries is open. So data, as old as the upload, under
// the location where "a" was recorded and closed, which a run lists again,
// is adopted, as before; and so is a copy at movedTo of an upload whose
// entry at testLocation was closed in a class change there, since "a2", in
// the class it is in now, stands for it there.
func TestPlanReconcile_DataWhereItsUploadIsStillRecordedIsAdopted(t *testing.T) {
	written := daysBefore(40).Add(-time.Minute)
	t.Run("where its entry was closed", func(t *testing.T) {
		a, _ := replicatedA()
		a = goneAt(a, daysBefore(10))
		listings := []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-a": movedUploadAt(dataIn("GLACIER_IR", gib, 1), written, written)})}
		_, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a)
		assert.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep))
	})
	t.Run("a copy where it is still stored", func(t *testing.T) {
		a, _ := replicatedA()
		a = goneAt(a, daysBefore(20))
		a2 := locatedEntry("a2", "p", config.StorageClassGlacier, gib, gib, 1)
		a2.UploadID, a2.Start, a2.AccrueFrom = "up-a", daysBefore(20), daysBefore(20)
		there := dataIn("GLACIER", gib, 1)
		listings := []ReconcileListing{
			listingAt(testLocation, map[string]ListedUpload{"up-a": movedUploadAt(there, written, written)}),
			listingAt(movedTo, map[string]ListedUpload{"up-a": movedUploadAt(there, written, written)}),
		}
		_, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a, a2)
		require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep))
		assert.Equal(t, movedTo, rep.Changes[0].Location)
	})
}

// TestPlanReconcile_ACopyOfClosedEntriesIsToldByWhenTheirDataWasWritten:
// "a" was recorded 60 days before the snapshot, and a correction 50 days
// before found its data grown, rewritten 52 days before, which was then
// replicated to movedTo. A run that didn't list movedTo closed "a". The copy
// there is as old as a's data as the ledger knows it was written, though
// newer than a's record, so it isn't adopted, but reported replica. With no
// final manifest there, --moved-at doesn't book it either: the run exits,
// changing nothing.
func TestPlanReconcile_ACopyOfClosedEntriesIsToldByWhenTheirDataWasWritten(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	a.Start, a.AccrueFrom = daysBefore(60), daysBefore(60)
	a.Closes = []AccrualClose{{ID: "grew", At: daysBefore(50), RemainingBytes: 2 * gib, RemainingObjects: 2, Reason: CloseReconcile}}
	a = goneAt(a, daysBefore(10))
	data := dataIn("GLACIER_IR", 2*gib, 2)
	listings := movedFrom(movedUploadAt(data, daysBefore(52), daysBefore(52)))
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a)
	assert.Empty(t, rep.Changes)
	assert.Len(t, out.Entries, 1)
	require.Len(t, rep.Untracked, 1)
	assert.Equal(t, ReconcileReplica, rep.Untracked[0].Code)

	unmanifested := movedFrom(ListedUpload{Data: datedAt(data, daysBefore(52), daysBefore(52)), Newest: daysBefore(52)})
	_, _, err := planReconcile(AccrualLedger{Entries: []AccrualEntry{a}}, ReconcileRequest{Project: "p", Adopt: true, At: reconcileAt,
		Listings: unmanifested, MovedAt: map[string]time.Time{"up-a": daysBefore(5)}}, testOpen, nil)
	require.ErrorIs(t, err, ErrMovedAt)
	assert.Contains(t, err.Error(), "isn't adopted: it has no final manifest")
}

// TestPlanReconcile_AReplicaInAnEntrysClassIsItsGrowth pins what the guard
// leaves (#1979 review, round 3): p's "pm" is recorded at movedTo, in
// GLACIER_IR, and "a", GLACIER_IR at testLocation, was replicated there and
// deleted here. The copy is in pm's class, so it can't be told from pm's own
// data, and isn't taken for a replica: "a" is closed as gone, and pm
// corrected to what its class holds (resized), both at the snapshot. So the
// copy isn't counted from when it was made, which errs low, nor counted
// while "a" is. No move is found, so --moved-at is refused.
func TestPlanReconcile_AReplicaInAnEntrysClassIsItsGrowth(t *testing.T) {
	a, _ := replicatedA()
	pm := locatedEntry("pm", "p", config.StorageClassGlacierIR, gib, gib, 1)
	pm.UploadID, pm.Location, pm.Start, pm.AccrueFrom = "up-a", movedTo, daysBefore(30), daysBefore(30)
	written := daysBefore(40).Add(-time.Minute)
	listings := movedFrom(movedUploadAt(dataIn("GLACIER_IR", 2*gib, 2), written, written))
	out, rep := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a, pm)
	require.ElementsMatch(t, []ReconcileCode{ReconcileGone, ReconcileResized}, codesOf(rep))
	assert.Empty(t, rep.Untracked, "nothing is reported replica")
	for _, c := range rep.Changes {
		if c.Code == ReconcileResized {
			assert.Equal(t, "pm", c.EntryID)
			assert.Equal(t, int64(2*gib), c.ToBytes, "the copy is pm's growth")
		}
	}
	closedA := entryByID(t, out, "a")
	end, ok := closedA.ClosedAt()
	require.True(t, ok)
	assert.Equal(t, reconcileAt, end, "a is closed at the snapshot")
	grown := entryByID(t, out, "pm")
	require.Len(t, grown.Closes, 1)
	assert.Equal(t, reconcileAt, grown.Closes[0].At, "pm grows from the snapshot")

	_, _, err := planReconcile(AccrualLedger{Entries: []AccrualEntry{a, pm}}, ReconcileRequest{Project: "p", Adopt: true, At: reconcileAt,
		Listings: listings, MovedAt: map[string]time.Time{"up-a": daysBefore(5)}}, testOpen, nil)
	require.ErrorIs(t, err, ErrMovedAt)
}

// TestPlanReconcile_AMoveDecidesTheDataItsEntryMayStandFor: p's "a" at
// testLocation, recorded 40 days before the snapshot, was copied by hand to
// movedTo 30 days before and deleted there; p's "b", recorded at s3://n/x 20
// days before, was closed there 10 days before. The data at movedTo is as
// old as b's, but "a" may have been moved there, so the move decides it: a
// run without --adopt reports "a" moved, and the data there, which it
// counts, not at all; one with --adopt books the move from its listing.
func TestPlanReconcile_AMoveDecidesTheDataItsEntryMayStandFor(t *testing.T) {
	a := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	a.Start, a.AccrueFrom = daysBefore(40), daysBefore(40)
	b := locatedEntry("b", "p", config.StorageClassGlacierIR, gib, gib, 1)
	b.UploadID, b.Location, b.Start, b.AccrueFrom = "up-a", "s3://n/x", daysBefore(20), daysBefore(20)
	b = goneAt(b, daysBefore(10))
	listings := movedFrom(movedUploadAt(dataIn("GLACIER_IR", gib, 1), daysBefore(30), daysBefore(30)))

	_, rep := planOf(t, ReconcileRequest{Project: "p", Listings: listings}, a, b)
	assert.Equal(t, []ReconcileCode{ReconcileMoved}, skipCodes(rep))
	assert.Empty(t, rep.Untracked, "a counts the data there")

	_, rep = planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, a, b)
	require.Equal(t, []ReconcileCode{ReconcileMovedClosed, ReconcileMovedOpened}, codesOf(rep))
	assert.Equal(t, daysBefore(30), rep.Changes[1].At)
}
