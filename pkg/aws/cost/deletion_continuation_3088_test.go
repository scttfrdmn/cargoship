package cost

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #3088's review, round 6: a re-attribute's continuation of an entry a
// reconcile opened at its snapshot keeps the entry's record, and was opened
// by the same listing. A deletion dated before that listing, which measured
// what the deletion left, closed the continuation all the same, so q booked
// nothing for data the listing saw stored, which errs low. It is left now,
// as the entry is (openedSince), by what the continuation records of the
// entry it continues (round 7, continuation_listed_3088_test.go).

// deletionOfAll is a deletion of all e is open for, in e's class, as a
// prune whose listing found nothing left gives it.
func deletionOfAll(e AccrualEntry) AccrualDeletion {
	bytes, objects, _ := e.openSize()
	return AccrualDeletion{UploadID: e.UploadID, Location: e.Location, Reason: ClosePrune, Classes: map[string]DeletedClass{
		e.listedClass(): {DeletedBytes: bytes, DeletedObjects: objects},
	}}
}

// reattributeAt is l with entry id re-attributed from its project to to at
// at, and the continuation.
func reattributeAt(t *testing.T, l AccrualLedger, id, to string, at time.Time) (AccrualLedger, AccrualEntry) {
	t.Helper()
	e := entryByID(t, l, id)
	ra := HandRequest{Op: HandReattribute, Project: e.Project, To: to, UploadID: e.UploadID, Location: e.Location,
		Class: e.listedClass(), Entry: e.ID, At: at, Note: to + "'s"}
	out, _, _, err := planHand(l, ra, at.Add(time.Hour), handAll)
	require.NoError(t, err)
	require.NoError(t, out.Validate())
	return out, reattributedTo(t, out, id)
}

// TestPlanDeletion_AContinuationOfAnEntryOpenedAtASnapshotIsMeasured: the
// reviewer's probe, for each entry a reconcile opens at its snapshot and
// dates before it, and through a second re-attribute (p to q to r), with
// the entries it continues in the ledger and once settlement has dropped
// them (round 7). A deletion dated the day before the snapshot leaves the
// continuation, which keeps its storage, and its skip says what opened it.
func TestPlanDeletion_AContinuationOfAnEntryOpenedAtASnapshotIsMeasured(t *testing.T) {
	for name, open := range openedBeforeTheSnapshot(t) {
		t.Run(name, func(t *testing.T) {
			o := open(t)
			once, q := reattributeAt(t, o.out, o.id, "q", o.snap.Add(24*time.Hour))
			twice, r := reattributeAt(t, once, q.ID, "r", o.snap.Add(48*time.Hour))
			for _, c := range []struct {
				name string
				l    AccrualLedger
				x    AccrualEntry
			}{
				{"q, p's continuation", once, q}, {"r, q's", twice, r},
				{"q, p settled away", without(once, o.id), q}, {"r, p and q settled away", without(twice, o.id, q.ID), r},
			} {
				from := c.x.accrueFrom()
				month := c.x.Cost(from, from.AddDate(0, 1, 0)).Storage
				require.Positive(t, month.ListCost, "or the case tests nothing")
				deleted, rep, err := planDeletion(c.l, deletionOfAll(c.x), o.snap.AddDate(0, 0, -1))
				require.NoError(t, err)
				if assert.Equal(t, []DeletionCode{DeletionMeasured}, leftCodes(rep), "%s: a listing after the deletion measured it", c.name) {
					assert.Contains(t, rep.Skipped[0].Reason, "it continues an entry")
				}
				x := entryByID(t, deleted, c.x.ID)
				assert.Empty(t, x.Closes, "%s: the data the listing saw stored is left", c.name)
				got := x.Cost(from, from.AddDate(0, 1, 0)).Storage
				assertAmount(t, month.ListCost, month.NetCost, got, c.name+": its storage")
			}
		})
	}
}

// TestPlanDeletion_AContinuationOfAnUnlistedEntryIsClosed: a continuation
// of an upload's own entry, which no listing opened, is closed by a
// deletion dated before its record, as before; and so is the entry itself.
func TestPlanDeletion_AContinuationOfAnUnlistedEntryIsClosed(t *testing.T) {
	x := locatedEntry("x", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
	x.Resumed = &AccrualResumed{At: recordedAt.Add(time.Hour), StoredBytes: x.PricedBytes(), Objects: x.Objects}
	l := AccrualLedger{Entries: []AccrualEntry{x}}
	require.NoError(t, l.Validate())
	once, q := reattributeAt(t, l, "x", "q", day(2027, 2, 1))
	for _, c := range []struct {
		name string
		l    AccrualLedger
		e    AccrualEntry
	}{{"the entry", l, x}, {"its continuation", once, q}} {
		deleted, rep, err := planDeletion(c.l, deletionOfAll(c.e), recordedAt.Add(30*time.Minute))
		require.NoError(t, err)
		assert.Empty(t, rep.Skipped, c.name)
		assert.Len(t, entryByID(t, deleted, c.e.ID).Closes, 1, "%s: closed", c.name)
	}
}

// without is l without the entries ids, as once settlement dropped them.
func without(l AccrualLedger, ids ...string) AccrualLedger {
	l.Entries = slices.DeleteFunc(slices.Clone(l.Entries), func(e AccrualEntry) bool { return slices.Contains(ids, e.ID) })
	return l
}

// TestPlanDeletion_AContinuationWhoseEntryIsGoneIsJudgedAsItWas: where the
// entry a continuation continues isn't in the ledger, as when settlement
// dropped it, the continuation is judged by what it records of that entry
// (round 7), as it is while the entry is there: one of an entry a listing
// opened is left by a deletion dated before its record, and one of an
// upload's own entry is closed by it. Round 6 took every continuation whose
// entry was gone for one a listing opened, which erred high for the second.
func TestPlanDeletion_AContinuationWhoseEntryIsGoneIsJudgedAsItWas(t *testing.T) {
	o := openedBeforeTheSnapshot(t)["an adoption dated from its earliest LastModified"](t)
	listed, ql := reattributeAt(t, o.out, o.id, "q", o.snap.Add(24*time.Hour))
	x := locatedEntry("x", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
	x.Resumed = &AccrualResumed{At: recordedAt.Add(time.Hour), StoredBytes: x.PricedBytes(), Objects: x.Objects}
	own, qo := reattributeAt(t, AccrualLedger{Entries: []AccrualEntry{x}}, "x", "q", day(2027, 2, 1))

	_, rep, err := planDeletion(without(listed, o.id), deletionOfAll(ql), o.snap.AddDate(0, 0, -1))
	require.NoError(t, err)
	if assert.Equal(t, []DeletionCode{DeletionMeasured}, leftCodes(rep), "a continuation of an entry a listing opened") {
		assert.Contains(t, rep.Skipped[0].Reason, "it continues an entry")
	}
	deleted, rep, err := planDeletion(without(own, "x"), deletionOfAll(qo), recordedAt.Add(30*time.Minute))
	require.NoError(t, err)
	assert.Empty(t, rep.Skipped, "a continuation of an upload's own entry")
	assert.Len(t, entryByID(t, deleted, qo.ID).Closes, 1, "closed, as it is with its entry there")
}
