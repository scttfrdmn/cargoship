package cost

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2880 review, round 2: a hold counted as storing from just before its run
// started, so a run that stored nothing left a 7-day reservation; create
// upload's one hold for every directory left the recorded ones' loads with
// the one that stopped; a ghostship writer's failed cycles each left one
// more; a left reservation was projected from now, which left out what its
// data cost since; an entry with no expiry it could read, and no name,
// blocked every gate for good, naming a command that couldn't remove it;
// and the names another writer wrote were printed as they were.

// storedReservations is store's reservations, as read.
func storedReservations(t *testing.T, store localStore) []budgetReservation {
	t.Helper()
	r, err := store.reservationStore().loadReservations(context.Background())
	require.NoError(t, err)
	return r.doc.Reservations
}

func TestReserveUploads_EachUploadHoldsItsOwnReservation(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	m := testManager(t, store, &bytes.Buffer{})
	_, err := m.ReserveUploads("p", HoldRequest{Loads: [][]NewUpload{bigLoad}}, HoldRequest{Loads: [][]NewUpload{bigLoad}})
	var over *BudgetExceededError
	require.ErrorAs(t, err, &over, "the uploads are checked together: each fits, both don't")

	holds, err := m.ReserveUploads("p", HoldRequest{Loads: [][]NewUpload{smallLoad}}, HoldRequest{Loads: [][]NewUpload{bigLoad}})
	require.NoError(t, err)
	require.Len(t, holds, 2)
	require.Len(t, storedReservations(t, store), 2, "a reservation each")
	storing(t, holds[0], "dir-1")
	holds[0].Recorded()
	left, err := holds[0].End()
	require.NoError(t, err)
	assert.False(t, left, "the first directory's record counts it")
	storing(t, holds[1], "dir-2")
	left, err = holds[1].End()
	require.NoError(t, err)
	assert.True(t, left, "the second stopped with data stored")

	rs := storedReservations(t, store)
	require.Len(t, rs, 1)
	assert.Equal(t, "dir-2", rs[0].UploadID)
	require.Len(t, rs[0].Loads, 1, "only its own load")
	assert.Equal(t, int64(300*gib), rs[0].Loads[0][0].Bytes)
}

func TestReserveUploads_ASeriesReplacesWhatItsFailedRunLeft(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	ms := []*Manager{testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})}
	cycle := HoldRequest{Series: "ghostship:writer-1", Loads: [][]NewUpload{bigLoad}}
	for i := range 3 { // a writer's cycles, each failing once it stored data
		holds, err := ms[0].ReserveUploads("p", cycle)
		require.NoError(t, err, "cycle %d: the reservation its failed cycle left is replaced, not counted", i)
		storing(t, holds[0], fmt.Sprintf("cycle-%d", i))
		left, err := holds[0].End()
		require.NoError(t, err)
		require.True(t, left)
		require.Len(t, storedReservations(t, store), 1, "cycle %d: they don't pile up", i)
	}
	other := cycle
	other.Series = "ghostship:writer-2"
	_, err := ms[1].ReserveUploads("p", other)
	var over *BudgetExceededError
	require.ErrorAs(t, err, &over, "another series counts it")
	assert.Contains(t, err.Error(), "upload cycle-2, a ghostship cycle, was left at")
	assert.Contains(t, err.Error(), "the writer's next cycle of its watch path uploads that change again")

	holds, err := ms[0].ReserveUploads("p", cycle)
	require.NoError(t, err)
	left, err := holds[0].End()
	require.NoError(t, err)
	assert.True(t, left, "a cycle that stored nothing still holds what the failed one stored")
}

func TestReserveUploads_AResumeCountsWhatItsLeftRunStored(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	ms := clockedManagers(t, store, clock, 2)
	h, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	storing(t, h, "up-1")
	_, err = h.End()
	require.NoError(t, err)
	stored := storedReservations(t, store)[0].Stored
	require.False(t, stored.IsZero())

	clock.add(time.Hour)
	resumed, err := ms[1].ReserveWindowBudgets("p", "up-1", bigLoad)
	require.NoError(t, err, "the resume replaces it")
	left, err := resumed.End() // it failed before it stored anything
	require.NoError(t, err)
	assert.True(t, left, "what the first run stored is still counted by no record")
	rs := storedReservations(t, store)
	require.Len(t, rs, 1)
	assert.True(t, rs[0].Stored.Equal(stored), "stored since the first run")
}

func TestJudgeReservations_ALeftOneIsProjectedFromWhenItsDataWasStored(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	ms := clockedManagers(t, store, clock, 2)
	h, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	storing(t, h, "up-1")
	_, err = h.End()
	require.NoError(t, err)
	tiny := 1e-6
	_, err = ms[1].UpdateProjectBudget("p", BudgetLimitsUpdate{MaxBudget: &tiny})
	require.NoError(t, err)

	reserved := func() float64 {
		t.Helper()
		_, err := ms[1].ReserveWindowBudgets("p", "", smallLoad)
		var over *BudgetExceededError
		require.ErrorAs(t, err, &over)
		return over.Projection.Reserved.NetCost
	}
	clock.add(time.Minute)
	fresh := reserved()
	clock.add(6 * 24 * time.Hour)
	later := reserved()
	// A lifetime window projects a month ahead: from when it was stored, the
	// six days since are counted too.
	assert.Greater(t, later, fresh*1.15, "six days stored count beside the month ahead: %v then %v", fresh, later)
}

func TestJudgeReservations_AnEntryWithNoExpiryItCanReadIsTakenAsExpired(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	ms := []*Manager{testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})}
	dead, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	dead.abandon()
	editReservations(t, store, func(e map[string]any) {
		delete(e, "id")
		delete(e, "upload_id")
		e["expires"] = "next tuesday"
	})

	h, err := ms[1].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err, "it doesn't block the gate for good")
	require.Len(t, h.Notes(), 1)
	assert.Contains(t, h.Notes()[0], "a reservation with no id has no expiry this cargoship can read, so it is taken as expired")
	assert.Equal(t, []string{h.res.ID}, reservationsIn(t, store), "and the gate's write drops it")
	require.NoError(t, h.Release())
}

func TestJudgeReservations_AnUnnamedEntryThatCantBeCountedSaysHowToRemoveIt(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	ms := []*Manager{testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})}
	dead, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	dead.abandon()
	editReservations(t, store, func(e map[string]any) {
		delete(e, "id")
		delete(e, "upload_id")
		firstLoad(e)["bytes"] = -1
	})

	_, err = ms[1].ReserveWindowBudgets("p", "", smallLoad)
	require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
	assert.Contains(t, err.Error(), "a reservation with no id can't be counted")
	assert.Contains(t, err.Error(), "`cargoship budget release --unreadable` removes it")

	gone, err := ms[1].ReleaseUnreadableReservations()
	require.NoError(t, err)
	require.Len(t, gone, 1)
	h, err := ms[1].ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err, "removed, it blocks nothing")
	require.NoError(t, h.Release())
	gone, err = ms[1].ReleaseUnreadableReservations()
	require.NoError(t, err)
	assert.Empty(t, gone, "none is left to remove")
}

func TestGate_ShowsTheNamesAnotherWriterWroteOnOneSafeLine(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	ms := clockedManagers(t, store, clock, 2)
	h, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	storing(t, h, "up-1")
	_, err = h.End()
	require.NoError(t, err)
	editReservations(t, store, func(e map[string]any) {
		e["upload_id"] = "up\x1b[2J\nforged line"
		e["host"] = "h\x1b]0;title\a"
	})

	_, err = ms[1].ReserveWindowBudgets("p", "", bigLoad)
	var over *BudgetExceededError
	require.ErrorAs(t, err, &over)
	for _, raw := range []string{"\x1b", "\a", "\nforged"} {
		assert.NotContains(t, err.Error(), raw, "the refusal")
	}
	assert.Contains(t, err.Error(), `upload up\x1b[2J\nforged line was left at`)
	assert.Contains(t, err.Error(), `by a run on h\x1b]0;title\a that stored`)

	clock.add(LeftReservationTTL + time.Minute)
	later, err := ms[1].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	defer func() { require.NoError(t, later.Release()) }()
	require.Len(t, later.Notes(), 1)
	note := later.Notes()[0]
	assert.False(t, strings.ContainsAny(note, "\x1b\a\n"), "the note: %q", note)
	assert.Contains(t, note, `upload up\x1b[2J\nforged line's reservation, left at`)
}

func TestManager_GateReservationsAreWhatEachBudgetCounts(t *testing.T) {
	store := reservedLifetimeBudget(t, 100)
	set := testManager(t, store, &bytes.Buffer{})
	require.NoError(t, set.SetProjectBudget("q", 100, 0, 0.8, 0.8))
	ms := []*Manager{testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})}
	running, err := ms[0].ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	defer func() { require.NoError(t, running.Release()) }()
	require.NoError(t, running.Name("up-run"))
	stopped, err := ms[1].ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	storing(t, stopped, "up-left")
	_, err = stopped.End()
	require.NoError(t, err)
	other, err := ms[1].ReserveWindowBudgets("q", "", smallLoad)
	require.NoError(t, err)
	defer func() { require.NoError(t, other.Release()) }()
	require.NoError(t, other.Name("up-q"))

	names := func(rs []GateReservation) (held, left []string) {
		for _, r := range rs {
			if r.Left.IsZero() {
				held = append(held, r.UploadID)
			} else {
				left = append(left, r.UploadID)
			}
		}
		return held, left
	}
	p, err := ms[0].GateReservations("p", false)
	require.NoError(t, err)
	held, left := names(p)
	assert.Equal(t, []string{"up-run"}, held, "p's in flight")
	assert.Equal(t, []string{"up-left"}, left, "and the one its stopped run left")
	all, err := ms[0].GateReservations("", true)
	require.NoError(t, err)
	held, _ = names(all)
	assert.ElementsMatch(t, []string{"up-run", "up-q"}, held, "the global budget counts every project's")
}
