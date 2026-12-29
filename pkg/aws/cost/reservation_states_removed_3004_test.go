package cost

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3004, F9: `cargoship resume clean` removes an upload's local resume
// state, by default once it is 24 hours old, while the reservation a run
// of the upload left lasts 7 days, saying to resume it: the resume then
// fails with no state to load. resume clean now marks the reservations of
// the states it removed as ones no resume can finish.

// leftBy puts in store a reservation of uploadID that a run on host left,
// at at, with mod applied, and a field a later release added.
func leftBy(t *testing.T, store localStore, uploadID, host string, at time.Time, mod func(*budgetReservation)) string {
	t.Helper()
	rs := store.reservationStore()
	r, err := rs.loadReservations(context.Background())
	require.NoError(t, err)
	res := budgetReservation{ID: newReservationID(), Holder: newReservationID(), Project: "p", UploadID: uploadID, Host: host,
		Loads: [][]reservedUpload{{reservedOf(smallLoad[0])}}, Made: at, Expires: at.Add(LeftReservationTTL), Left: at, Stored: at}
	if mod != nil {
		mod(&res)
	}
	raw, err := json.Marshal(res)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	fields["later_field"] = "kept"
	raw, err = json.Marshal(fields)
	require.NoError(t, err)
	res.raw = raw
	require.NoError(t, rs.saveReservations(context.Background(), reservationDoc{Reservations: append(r.doc.Reservations, res)}, r.token))
	return res.ID
}

func TestMarkResumeStatesRemoved_MarksOnlyTheLeftReservationsOfThisHostsStates(t *testing.T) {
	store, _ := localTestStore(t)
	m := testManager(t, store, &bytes.Buffer{})
	host, _ := os.Hostname()
	at := time.Now().UTC().Add(-time.Hour)
	mine := leftBy(t, store, "up-1", host, at, nil)
	noHost := leftBy(t, store, "up-2", "", at, nil)
	other := leftBy(t, store, "up-1", "another-host", at, nil)
	done := leftBy(t, store, "up-3", host, at, func(r *budgetReservation) { r.Completed = at })
	unrelated := leftBy(t, store, "up-4", host, at, nil)
	held := leftBy(t, store, "up-5", host, at, func(r *budgetReservation) {
		r.Left, r.Expires = time.Time{}, time.Now().Add(ReservationTTL) // a run holds it
	})

	marked, err := m.MarkResumeStatesRemoved(host, "up-1", "up-2", "up-3", "up-5")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"up-1", "up-2"}, marked)

	by := map[string]budgetReservation{}
	for _, r := range storedReservations(t, store) {
		by[r.ID] = r
	}
	assert.True(t, by[mine].StateRemoved, "this host's left reservation of a state it removed")
	assert.True(t, by[noHost].StateRemoved, "one that names no host")
	assert.False(t, by[other].StateRemoved, "another host may still hold a state of the upload")
	assert.False(t, by[done].StateRemoved, "a completed upload's has nothing to resume")
	assert.False(t, by[unrelated].StateRemoved, "an upload whose state it didn't remove")
	assert.False(t, by[held].StateRemoved, "a run holds it, and its next write puts it back as it holds it")
	assert.Regexp(t, `"later_field":\s*"kept"`, string(by[mine].raw), "written back as read, with the mark")

	gate, err := m.GateReservations("p", false)
	require.NoError(t, err)
	for _, g := range gate {
		if g.ID == mine {
			assert.True(t, g.StateRemoved)
			assert.NotContains(t, leftReservationText(g), "cargoship resume", "no resume can finish it")
			assert.Contains(t, leftReservationText(g), "removed its resume state, so no resume can finish it")
		}
	}

	again, err := m.MarkResumeStatesRemoved(host, "up-1")
	require.NoError(t, err)
	assert.Empty(t, again, "it is marked already")
}
