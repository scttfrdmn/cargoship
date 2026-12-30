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

// removedStates is the removed states of ids, each saying nothing else of
// its upload.
func removedStates(ids ...string) []RemovedResumeState {
	var states []RemovedResumeState
	for _, id := range ids {
		states = append(states, RemovedResumeState{UploadID: id})
	}
	return states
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

	marked, err := m.MarkResumeStatesRemoved(host, removedStates("up-1", "up-2", "up-3", "up-5")...)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"up-1"}, marked)

	by := map[string]budgetReservation{}
	for _, r := range storedReservations(t, store) {
		by[r.ID] = r
	}
	assert.True(t, by[mine].StateRemoved, "this host's left reservation of a state it removed")
	assert.False(t, by[noHost].StateRemoved, "one that names no host may be another machine's (#3046 review)")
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

	again, err := m.MarkResumeStatesRemoved(host, removedStates("up-1")...)
	require.NoError(t, err)
	assert.Empty(t, again, "it is marked already")
}

// TestMarkResumeStatesRemoved_OnlyWhatTheRemovedStateCanBe is the #3046
// review's: a reservation is marked only when it was left by a run on
// this host, by its own non-empty name; in the state's project, at its
// location when both name one; made no earlier than the state's upload
// began; and left, not only stopped renewing, whose run may still be
// storing. The mark records the state's location where the reservation
// names none, so its ways on name the upload's own URL.
func TestMarkResumeStatesRemoved_OnlyWhatTheRemovedStateCanBe(t *testing.T) {
	store, _ := localTestStore(t)
	m := testManager(t, store, &bytes.Buffer{})
	host, _ := os.Hostname()
	at := time.Now().UTC().Add(-time.Hour)
	state := func(id string) RemovedResumeState {
		return RemovedResumeState{UploadID: id, Project: "p", ProjectKnown: true, Location: "s3://b/" + id,
			Started: at.Add(-time.Hour)}
	}
	located := leftBy(t, store, "up-1", host, at, nil)
	noHost := leftBy(t, store, "up-2", "", at, nil)
	stopped := leftBy(t, store, "up-3", host, at, func(r *budgetReservation) {
		r.Left, r.Expires, r.Keep = time.Time{}, at.Add(ReservationTTL), at.Add(LeftReservationTTL) // stopped renewing
	})
	elsewhere := leftBy(t, store, "up-4", host, at, func(r *budgetReservation) { r.Location = "s3://b/elsewhere" })
	ownLocation := leftBy(t, store, "up-5", host, at, func(r *budgetReservation) { r.Location = "s3://b/up-5" })
	otherProject := leftBy(t, store, "up-6", host, at, func(r *budgetReservation) { r.Project = "q" })
	before := leftBy(t, store, "up-7", host, at.Add(-3*time.Hour), nil) // made before the state's upload began

	var states []RemovedResumeState
	for _, id := range []string{"up-1", "up-2", "up-3", "up-4", "up-5", "up-6", "up-7"} {
		states = append(states, state(id))
	}
	_, err := m.MarkResumeStatesRemoved("", states...)
	require.NoError(t, err)
	for _, r := range storedReservations(t, store) {
		assert.False(t, r.StateRemoved, "no host name: nothing is this host's")
	}

	marked, err := m.MarkResumeStatesRemoved(host, states...)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"up-1", "up-5"}, marked)
	by := map[string]budgetReservation{}
	for _, r := range storedReservations(t, store) {
		by[r.ID] = r
	}
	assert.True(t, by[located].StateRemoved)
	assert.Equal(t, "s3://b/up-1", by[located].Location, "the state's location, so its ways on name the upload's own URL")
	assert.Regexp(t, `"location":\s*"s3://b/up-1"`, string(by[located].raw), "written back as read, with the location")
	assert.True(t, by[ownLocation].StateRemoved)
	assert.Equal(t, "s3://b/up-5", by[ownLocation].Location)
	assert.False(t, by[noHost].StateRemoved, "a reservation that names no host may be another machine's")
	assert.False(t, by[stopped].StateRemoved, "a run that stopped renewing may still be storing")
	assert.False(t, by[elsewhere].StateRemoved, "another location's upload")
	assert.False(t, by[otherProject].StateRemoved, "another project's")
	assert.False(t, by[before].StateRemoved, "made before the state's upload began")
}
