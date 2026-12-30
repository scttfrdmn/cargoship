package cost

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #2880 review: a hold was released as its command returned, whatever its
// run stored, so an upload a signal stopped after it stored data, or whose
// record failed, dropped its reservation, and the next gate admitted the
// budget again on top of data no record counted. And one reservation that
// didn't validate, expired or not, made the whole document corrupt, so a
// reservation a later release wrote, or a bad one nothing pruned, refused
// every cost-budgeted upload until someone deleted the file.

// editReservations rewrites store's reservations, each through edit, as
// another process (or a later release) might have written them.
func editReservations(t *testing.T, store localStore, edit func(e map[string]any)) {
	t.Helper()
	path, err := store.file()
	require.NoError(t, err)
	file := reservationSibling(path)
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))
	for _, e := range doc["reservations"].([]any) {
		edit(e.(map[string]any))
	}
	data, err = json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, data, 0o600))
}

// firstLoad is e's first load's first class, to edit.
func firstLoad(e map[string]any) map[string]any {
	return e["loads"].([]any)[0].([]any)[0].(map[string]any)
}

// reservationFile is store's reservations file as it is now.
func reservationFile(t *testing.T, store localStore) string {
	t.Helper()
	path, err := store.file()
	require.NoError(t, err)
	data, err := os.ReadFile(reservationSibling(path))
	require.NoError(t, err)
	return string(data)
}

// smallLoad is 1 GiB of STANDARD: a few cents, which fits beside bigLoad.
var smallLoad = []NewUpload{gatedUpload(config.StorageClassStandard, gib, 1)}

func TestJudgeReservations_AnExpiredOneIsLeftOutWhateverItHolds(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC()}
	ms := clockedManagers(t, store, clock, 2)
	dead, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	dead.abandon()
	editReservations(t, store, func(e map[string]any) { firstLoad(e)["bytes"] = -1 })
	clock.add(ReservationTTL + time.Minute)

	h, err := ms[1].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err, "an expired reservation isn't counted, however it is broken")
	defer func() { require.NoError(t, h.Release()) }()
	assert.Equal(t, []string{h.res.ID}, reservationsIn(t, store), "and the write drops it")
}

func TestJudgeReservations_ALiveOneThatCantBeCountedRefusesNamingIt(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	ms := []*Manager{testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})}
	dead, err := ms[0].ReserveWindowBudgets("p", "up-9", bigLoad)
	require.NoError(t, err)
	dead.abandon()
	editReservations(t, store, func(e map[string]any) { firstLoad(e)["bytes"] = -1 })
	before := reservationFile(t, store)

	h, err := ms[1].ReserveWindowBudgets("p", "", smallLoad)
	assert.Nil(t, h)
	var ue *BudgetUnenforceableError
	require.ErrorAs(t, err, &ue)
	assert.ErrorIs(t, err, ErrBudgetStoreCorrupt)
	assert.Contains(t, err.Error(), "upload up-9's reservation can't be counted: its load 0 in STANDARD: a negative size: -1 bytes")
	// #2880 review, round 7: by its own id, which removes it alone, not
	// the upload's, which removes every reservation of the upload.
	assert.Contains(t, err.Error(), "`cargoship budget release "+dead.res.ID+"` removes it")
	assert.Equal(t, before, reservationFile(t, store), "nothing is written over it")
}

func TestJudgeReservations_AClassThisBuildDoesntPriceIsCountedHigh(t *testing.T) {
	t.Run("a load that fits, counted high, is said so", func(t *testing.T) {
		store := reservedLifetimeBudget(t, 10)
		ms := []*Manager{testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})}
		newer, err := ms[0].ReserveWindowBudgets("p", "", smallLoad)
		require.NoError(t, err)
		newer.abandon()
		editReservations(t, store, func(e map[string]any) { firstLoad(e)["class"] = "STANDARD_NEXT" })

		h, err := ms[1].ReserveWindowBudgets("p", "", smallLoad)
		require.NoError(t, err, "a later release's class doesn't refuse")
		defer func() { require.NoError(t, h.Release()) }()
		require.Len(t, h.Notes(), 1)
		assert.Contains(t, h.Notes()[0], "a storage class this cargoship doesn't price")
		assert.Contains(t, h.Notes()[0], "so it is counted high")
		assert.Len(t, reservationsIn(t, store), 2, "and it stays")
	})
	t.Run("counted high, it refuses what fits beside it at its own class", func(t *testing.T) {
		store := reservedLifetimeBudget(t, 10)
		ms := []*Manager{testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})}
		// 300 GiB of STANDARD is about $5.56 here: two fit under $10 at
		// STANDARD's month, not in the longest minimum storage duration.
		newer, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
		require.NoError(t, err)
		newer.abandon()
		editReservations(t, store, func(e map[string]any) {
			firstLoad(e)["class"] = "STANDARD_NEXT"
			firstLoad(e)["bytes"] = 150 * gib
		})
		_, err = ms[1].ReserveWindowBudgets("p", "", []NewUpload{gatedUpload(config.StorageClassStandard, 150*gib, 1)})
		var over *BudgetExceededError
		require.ErrorAs(t, err, &over, "150 GiB at STANDARD's price for 180 days is over what's left")
		assert.Contains(t, err.Error(), "1 of them counted high: in a storage class this cargoship doesn't price")
	})
	t.Run("no storage price: the table's highest", func(t *testing.T) {
		store := reservedLifetimeBudget(t, 10)
		ms := []*Manager{testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})}
		newer, err := ms[0].ReserveWindowBudgets("p", "", smallLoad)
		require.NoError(t, err)
		newer.abandon()
		editReservations(t, store, func(e map[string]any) {
			firstLoad(e)["class"] = "STANDARD_NEXT"
			firstLoad(e)["rate"].(map[string]any)["list"] = 0
		})
		h, err := ms[1].ReserveWindowBudgets("p", "", smallLoad)
		require.NoError(t, err)
		defer func() { require.NoError(t, h.Release()) }()
		assert.Len(t, h.Notes(), 1)
	})
}

func TestReservations_AFieldALaterReleaseWroteStaysWhenAnotherGateWrites(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	ms := []*Manager{testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})}
	newer, err := ms[0].ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	newer.abandon()
	editReservations(t, store, func(e map[string]any) { e["priority"] = "fleet" })

	h, err := ms[1].ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	assert.Contains(t, reservationFile(t, store), `"priority": "fleet"`, "the other reservation is written back as it was read")
	require.NoError(t, h.Release())
	assert.Contains(t, reservationFile(t, store), `"priority": "fleet"`, "by a release too")
}

func TestBudgetHold_EndLeavesWhatNoRecordCounts(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	ms := clockedManagers(t, store, clock, 3)
	h, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	storing(t, h, "up-1")
	clock.add(time.Minute)
	left, err := h.End() // stopped: no record counts what it stored
	require.NoError(t, err)
	assert.True(t, left, "what the run stored isn't counted, so its reservation stays")
	select {
	case <-h.g.done:
	default:
		t.Fatal("a left reservation isn't renewed")
	}
	r, err := store.reservationStore().loadReservations(t.Context())
	require.NoError(t, err)
	require.Len(t, r.doc.Reservations, 1)
	res := r.doc.Reservations[0]
	assert.Equal(t, "up-1", res.UploadID)
	assert.True(t, res.Left.Equal(clock.now()), "left now")
	assert.True(t, res.Expires.Equal(clock.now().Add(LeftReservationTTL)), "for LeftReservationTTL")

	clock.add(2 * ReservationTTL)
	_, err = ms[1].ReserveWindowBudgets("p", "", bigLoad)
	var over *BudgetExceededError
	require.ErrorAs(t, err, &over, "past the TTL of a held one, it is still counted")
	assert.Contains(t, err.Error(), "upload up-1 was left at")
	assert.Contains(t, err.Error(), "`cargoship resume up-1` there")
	assert.Contains(t, err.Error(), "`cargoship budget release up-1` removes the reservation")
	_, err = ms[0].ReserveWindowBudgets("p", "", bigLoad)
	require.ErrorAs(t, err, &over, "its own manager's next gate counts it too: it isn't held")

	resumed, err := ms[2].ReserveWindowBudgets("p", "up-1", bigLoad)
	require.NoError(t, err, "a resume of the upload replaces it")
	assert.Equal(t, []string{resumed.res.ID}, reservationsIn(t, store))
	storing(t, resumed, "up-1")
	resumed.Recorded(UploadRecord{})
	left, err = resumed.End()
	require.NoError(t, err)
	assert.False(t, left, "its record counts what it stored, so it goes")
	assert.Empty(t, reservationsIn(t, store))
}

func TestBudgetHold_EndReleasesOnceNothingIsLeftUncounted(t *testing.T) {
	for name, tc := range map[string]struct {
		marks func(t *testing.T, h *BudgetHold)
		left  bool
	}{
		"its run stored nothing":           {func(*testing.T, *BudgetHold) {}, false},
		"named, and stored nothing":        {func(t *testing.T, h *BudgetHold) { require.NoError(t, h.Name("up-1")) }, false},
		"its record counts what it stored": {func(t *testing.T, h *BudgetHold) { require.NoError(t, h.Stored()); h.Recorded(UploadRecord{}) }, false},
		"what it stored was deleted":       {func(t *testing.T, h *BudgetHold) { require.NoError(t, h.Stored()); h.Cleared() }, false},
		"a record before it stored":        {func(t *testing.T, h *BudgetHold) { h.Recorded(UploadRecord{}); require.NoError(t, h.Stored()) }, false},
		"stored, and no record":            {func(t *testing.T, h *BudgetHold) { require.NoError(t, h.Stored()) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			store := reservedLifetimeBudget(t, 10)
			h, err := testManager(t, store, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
			require.NoError(t, err)
			tc.marks(t, h)
			left, err := h.End()
			require.NoError(t, err)
			assert.Equal(t, tc.left, left)
			assert.Equal(t, tc.left, len(reservationsIn(t, store)) == 1)
			left, err = h.End()
			require.NoError(t, err)
			assert.False(t, left, "a second End does nothing")
		})
	}
	left, err := (*BudgetHold)(nil).End()
	require.NoError(t, err)
	assert.False(t, left, "nor does a nil hold's")
}

func TestBudgetHold_ALeftReservationThatExpiresIsSaidToBeUncounted(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC()}
	ms := clockedManagers(t, store, clock, 2)
	h, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	storing(t, h, "up-1")
	left, err := h.End()
	require.NoError(t, err)
	require.True(t, left)
	clock.add(LeftReservationTTL + time.Minute)

	hb, err := ms[1].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err, "expired, it counts no longer")
	defer func() { require.NoError(t, hb.Release()) }()
	require.Len(t, hb.Notes(), 1)
	assert.Contains(t, hb.Notes()[0], "upload up-1's reservation, left at")
	assert.Contains(t, hb.Notes()[0], "so the budget gate no longer counts it: what that run stored, if it is still in S3, is counted by no record")
	assert.Equal(t, []string{hb.res.ID}, reservationsIn(t, store), "the gate that says so drops it")
}

func TestBudgetHold_ARenewalLeavesALeftReservationForTheGateToDrop(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC()}
	ms := clockedManagers(t, store, clock, 2)
	h, err := ms[0].ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	storing(t, h, "up-1")
	_, err = h.End()
	require.NoError(t, err)
	running, err := ms[1].ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	defer func() { require.NoError(t, running.Release()) }()
	clock.add(LeftReservationTTL + time.Minute)
	require.NoError(t, running.renew())
	assert.Len(t, reservationsIn(t, store), 2, "a renewal doesn't drop it unsaid")
}

func TestBudgetHold_AResumedRunReplacesTheLeftReservationOfItsUpload(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	ms := []*Manager{testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})}
	h, err := ms[0].ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	storing(t, h, "up-1")
	_, err = h.End()
	require.NoError(t, err)

	// A resume whose gate didn't know the upload (a ghostship cycle's own):
	// its run names it once the pipeline made it.
	again, err := ms[1].ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	require.Len(t, reservationsIn(t, store), 2)
	storing(t, again, "up-1")
	assert.Equal(t, []string{again.res.ID}, reservationsIn(t, store), "it replaces the left one")
	again.Recorded(UploadRecord{})
	_, err = again.End()
	require.NoError(t, err)
}

func TestManager_ReleaseReservations(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	ms := []*Manager{testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})}
	h, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	storing(t, h, "up-1")
	_, err = h.End()
	require.NoError(t, err)
	unnamed, err := ms[1].ReserveWindowBudgets("q-less", "", smallLoad)
	require.NoError(t, err)
	assert.Nil(t, unnamed, "no budget for that project")

	gone, _, err := ms[1].ReleaseReservations("nope")
	require.NoError(t, err)
	assert.Empty(t, gone, "none names it")
	gone, _, err = ms[1].ReleaseReservations("up-1")
	require.NoError(t, err)
	require.Len(t, gone, 1)
	assert.Equal(t, "up-1", gone[0].UploadID)
	assert.Equal(t, "p", gone[0].Project)
	assert.False(t, gone[0].Left.IsZero())
	assert.Empty(t, reservationsIn(t, store))

	// One that can't be counted, by its own id.
	bad, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	bad.abandon()
	editReservations(t, store, func(e map[string]any) { firstLoad(e)["bytes"] = -1 })
	_, err = ms[1].ReserveWindowBudgets("p", "", smallLoad)
	require.True(t, errors.Is(err, ErrBudgetStoreCorrupt), "%v", err)
	gone, _, err = ms[1].ReleaseReservations(bad.res.ID)
	require.NoError(t, err)
	require.Len(t, gone, 1)
	h2, err := ms[1].ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err, "with it gone, the gate goes on")
	require.NoError(t, h2.Release())
}
