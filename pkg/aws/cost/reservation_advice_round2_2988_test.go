package cost

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2988 review, round 2: a reservation's release by its own id was said to
// remove "it, and only it", where it removed every reservation with that id,
// a running upload's countable twin among them, and every reservation whose
// upload's id that was too; reservations that couldn't be read, for any
// reason but a document that couldn't be used, or written, were called an
// accrual ledger that can't be used; and the delete advice took any failure
// of `cargoship list` for an upload that didn't complete.

// twinReservations is a store with two reservations of project p, of
// uploads up-a and up-b, the second given the first's id by edit, which
// may change it further: a's run holds a, and b's left b.
func twinReservations(t *testing.T, edit func(e map[string]any)) (localStore, []*Manager, *BudgetHold) {
	t.Helper()
	store := reservedLifetimeBudget(t, 10)
	ms := []*Manager{testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{}),
		testManager(t, store, &bytes.Buffer{})}
	a, err := ms[0].ReserveWindowBudgets("p", "up-a", smallLoad)
	require.NoError(t, err)
	t.Cleanup(a.abandon)
	b, err := ms[1].ReserveWindowBudgets("p", "up-b", smallLoad)
	require.NoError(t, err)
	storing(t, b, "up-b")
	left, err := b.End()
	require.NoError(t, err)
	require.True(t, left)
	editReservations(t, store, func(e map[string]any) {
		if e["id"] == b.res.ID {
			e["id"] = a.res.ID
			if edit != nil {
				edit(e)
			}
		}
	})
	return store, ms, a
}

func TestReleaseReservations_OneThatCantBeCountedKeepsItsCountableTwin(t *testing.T) {
	store, ms, a := twinReservations(t, func(e map[string]any) { firstLoad(e)["bytes"] = -1 })
	_, err := ms[2].ReserveWindowBudgets("p", "", smallLoad)
	require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
	assert.Contains(t, err.Error(), "upload up-b's reservation can't be counted: its load 0 in STANDARD: a negative size")
	assert.Contains(t, err.Error(), "`cargoship budget release "+a.res.ID+"` removes it, and any other with its id that can't be "+
		"counted either, keeping each that can be; but if its run stored data, a record then counts none of that")
	assert.NotContains(t, err.Error(), "only it")

	gone, kept, err := ms[2].ReleaseReservations(a.res.ID)
	require.NoError(t, err)
	require.Len(t, gone, 1)
	assert.Equal(t, "up-b", gone[0].UploadID, "the one that can't be counted")
	require.Len(t, kept, 1)
	assert.Equal(t, "up-a", kept[0].UploadID, "its twin, a running upload's, is kept")
	assert.True(t, kept[0].Countable, "kept as one that can be counted")
	assert.Equal(t, []string{a.res.ID}, reservationsIn(t, store))
	h, err := ms[2].ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err, "the gate goes on")
	require.NoError(t, h.Release())
}

func TestReleaseReservations_AnOwnIDNamesNoUploadThatSharesIt(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	ms := []*Manager{testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})}
	var hs []*BudgetHold
	for _, up := range []string{"up-a", "up-b"} {
		h, err := ms[0].ReserveWindowBudgets("p", up, smallLoad)
		require.NoError(t, err)
		storing(t, h, up)
		left, err := h.End()
		require.NoError(t, err)
		require.True(t, left)
		hs = append(hs, h)
	}
	// b's upload's id is a's own: S3 holds that id's data, if any, as b's.
	editReservations(t, store, func(e map[string]any) {
		if e["id"] == hs[1].res.ID {
			e["upload_id"] = hs[0].res.ID
		}
	})
	gone, kept, err := ms[1].ReleaseReservations(hs[0].res.ID)
	require.NoError(t, err)
	require.Len(t, gone, 1)
	assert.Equal(t, "up-a", gone[0].UploadID)
	assert.Empty(t, kept)
	assert.Equal(t, []string{hs[1].res.ID}, reservationsIn(t, store), "the upload's, named by another id, stays")
}

func TestJudgeReservations_ADuplicateSaysItsReleaseTakesEveryOneWithItsID(t *testing.T) {
	refusal := func(t *testing.T, m *Manager, id string) {
		t.Helper()
		_, err := m.ReserveWindowBudgets("p", "", smallLoad)
		require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
		text := err.Error()
		assert.Contains(t, text, "'s reservation can't be counted: its id is another reservation's too; it doesn't expire until ")
		assert.Contains(t, text, ", so the gate can't leave it out. A run in flight that holds that id writes its own in place of "+
			"every reservation with it at its next renewal, within 5 minutes, and the gate goes on; if the gate still refuses "+
			"then, `cargoship budget release "+id+"` removes every reservation with that id, not only this one. Either way, "+
			"what the others' runs stored, if anything, is then counted by no record, so check `cargoship budget status "+
			"--global` first, which shows the runs that made them, and whether they left them holding data they stored: once "+
			"they are gone, resume their uploads, or record what they stored (`cargoship budget reconcile PROJECT --location "+
			"s3://BUCKET/PREFIX --adopt`, a dry run, and then with --apply)")
		assert.NotContains(t, text, "only it")
	}
	t.Run("its release removes each", func(t *testing.T) {
		store, ms, a := twinReservations(t, nil)
		refusal(t, ms[2], a.res.ID)
		gone, kept, err := ms[2].ReleaseReservations(a.res.ID)
		require.NoError(t, err)
		assert.Len(t, gone, 2, "every reservation with that id")
		assert.Empty(t, kept)
		assert.Empty(t, reservationsIn(t, store))
		require.NoError(t, a.renew())
		assert.Equal(t, []string{a.res.ID}, reservationsIn(t, store), "the run that holds it puts its own back")
	})
	t.Run("the run that holds it replaces each", func(t *testing.T) {
		store, ms, a := twinReservations(t, nil)
		refusal(t, ms[2], a.res.ID)
		require.NoError(t, a.renew())
		assert.Equal(t, []string{a.res.ID}, reservationsIn(t, store))
		h, err := ms[2].ReserveWindowBudgets("p", "", smallLoad)
		require.NoError(t, err, "the gate goes on")
		require.NoError(t, h.Release())
	})
	t.Run("budget status names it, whatever its project", func(t *testing.T) {
		_, ms, a := twinReservations(t, nil)
		rs, err := ms[2].GateReservations("q", false)
		require.NoError(t, err)
		require.Len(t, rs, 1, "the one the gate refuses for")
		assert.Equal(t, a.res.ID, rs[0].ID)
		assert.Equal(t, "its id is another reservation's too", rs[0].Unreadable)
		assert.True(t, rs[0].SharedID)
		rs, err = ms[2].GateReservations("p", false)
		require.NoError(t, err)
		require.Len(t, rs, 2)
		shared := 0
		for _, r := range rs {
			if r.SharedID {
				shared++
			}
		}
		assert.Equal(t, 1, shared, "the first is counted, as the gate counts it")
	})
}

// failingReservationReads is a local store whose reservations' reads fail,
// as a read that S3 or the file system fails, not one of a document that
// can't be used.
type failingReservationReads struct{ localStore }

func (s failingReservationReads) reservationStore() reservationStore {
	return failingReads{s.localStore.reservationStore()}
}

type failingReads struct{ reservationStore }

func (failingReads) loadReservations(context.Context) (reservationRead, error) {
	return reservationRead{}, errors.New("injected reservations read failure")
}

// brokenReservationsS3 is an s3API that answers the read of the budget
// gate's reservations with a 500.
type brokenReservationsS3 struct{ *fakeS3 }

func (b brokenReservationsS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if strings.HasSuffix(aws.ToString(in.Key), reservationsName) {
		return nil, serverError(http.StatusInternalServerError, "InternalError")
	}
	return b.fakeS3.GetObject(ctx, in, opts...)
}

func TestReserveWindowBudgets_ReservationsThatCantBeReadOrWrittenAreNoLedgerFault(t *testing.T) {
	const readLead = "the cost budget can't be enforced: the budget gate's reservations can't be read, but the accrual ledger " +
		"itself is fine: read the budget gate's reservations: "
	assertNotTheLedgers := func(t *testing.T, err error, lead string) {
		t.Helper()
		var ue *BudgetUnenforceableError
		require.ErrorAs(t, err, &ue)
		assert.True(t, strings.HasPrefix(err.Error(), lead), "%v", err)
		assert.NotContains(t, err.Error(), "the accrual ledger can't be used")
		assert.NotContains(t, err.Error(), "accrual ledger is corrupt")
		assert.False(t, errors.Is(err, ErrBudgetStoreCorrupt), "nothing is corrupt: %v", err)
	}
	t.Run("a local read", func(t *testing.T) {
		store := reservedLifetimeBudget(t, 10)
		path, err := store.file()
		require.NoError(t, err)
		require.NoError(t, os.Mkdir(reservationSibling(path), 0o700)) // a read that fails
		_, err = testManager(t, store, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
		assertNotTheLedgers(t, err, readLead+"read budget gate reservations ")
	})
	t.Run("a read that fails", func(t *testing.T) {
		store := reservedLifetimeBudget(t, 10)
		_, err := testManager(t, failingReservationReads{store}, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
		assertNotTheLedgers(t, err, readLead+"injected reservations read failure")
	})
	t.Run("an S3 read", func(t *testing.T) {
		isolateBudgetStore(t)
		f := newFakeS3()
		set := testManager(t, newTestS3Store(f), nil)
		require.NoError(t, set.SetProjectBudget("p", 10, 0, 0.8, 0.8))
		_, err := set.UpdateProjectBudget("p", BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowLifetime}})
		require.NoError(t, err)
		_, err = testManager(t, newS3Store(context.Background(), brokenReservationsS3{f}, "test-bucket", ".cargoship/", nil), nil).
			ReserveWindowBudgets("p", "", smallLoad)
		assertNotTheLedgers(t, err, readLead+"read s3://test-bucket/.cargoship/accrual/v1/reservations.json: ")
	})
	t.Run("a write", func(t *testing.T) {
		var fail atomic.Bool
		fail.Store(true)
		store := reservedLifetimeBudget(t, 10)
		_, err := testManager(t, flakyReservations{localStore: store, fail: &fail}, &bytes.Buffer{}).
			ReserveWindowBudgets("p", "", smallLoad)
		assertNotTheLedgers(t, err, "the cost budget can't be enforced: the budget gate's reservation can't be written, but the "+
			"accrual ledger itself is fine: write the budget gate's reservation: injected reservations write failure")
	})
}

// releasedOnceNothingIsStored is the release of adviceBase's reservation
// once delete's dry run says nothing of its upload is stored, as it says it
// (cmd's TestDeleteDryRun_SaysWhatTheReservationAdviceQuotes), and, #2988
// review, round 3, only after a first dry run of that URL listed objects of
// it (releasedAfterADelete). #3018: what a first dry run that finds nothing
// means depends on whether the reservation records its location
// (releasedAfterAListingDryRun, releasedAtTheRecordedLocation).
const releasedOnceNothingIsStored = releasedAfterADelete

// TestDeleteWaysText_TellsACompletedUploadByWhatDeleteReads: only delete's
// dry run naming an upload interrupted or with no manifest is of one that
// didn't complete. One that names it with neither read its final manifest,
// and one that fails says nothing of it. Each quote is the dry run's own
// (cmd's TestDeleteDryRun_SaysWhatTheReservationAdviceQuotes).
func TestDeleteWaysText_TellsACompletedUploadByWhatDeleteReads(t *testing.T) {
	text := DeleteWaysText(adviceBase(), true)
	assertInOrder(t, text, "first check that it is your stopped run's",
		"Then `cargoship delete s3://b/p/uploads/up-1 --dry-run` reads it as the delete would, and deletes nothing. If it says "+
			"`Will delete upload: up-1`, it read the upload's final manifest, so the upload completed: don't delete it",
		"Only `Will delete interrupted upload: up-1` or `Will delete upload with no manifest: up-1` is of one that didn't "+
			"complete, and a dry run that fails can't tell (an encrypted manifest read without its key, a denied read, a network "+
			"failure): stop, and find out why with the uploader's key or credentials.",
		"For one that didn't complete, delete what it lists (`cargoship delete s3://b/p/uploads/up-1`).",
		"If the dry run says `⛔ This delete would be REFUSED`, don't delete: it refuses one written to in the last few minutes, "+
			"as a run still storing it may be, so wait, and run the dry run again; any other refusal says why.",
		releasedOnceNothingIsStored)
	assert.NotContains(t, text, "cargoship list", "list fails for reasons that say nothing of whether it completed")
	assert.NotContains(t, text, "finds nothing stored")
}
