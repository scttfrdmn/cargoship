package cost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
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
	assert.ElementsMatch(t, []string{"up-1"}, marked.MarkedUploads())
	require.Len(t, marked.Held, 1, "round 3: the run that holds up-5's says to resume it, so its state is to be kept")
	assert.Equal(t, held, marked.Held[0].ID)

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
	assert.Empty(t, again.Marked, "it is marked already")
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
	none, err := m.MarkResumeStatesRemoved("", states...)
	require.NoError(t, err)
	assert.Empty(t, none.Marked)
	assert.Empty(t, none.Held)
	for _, r := range storedReservations(t, store) {
		assert.False(t, r.StateRemoved, "no host name: nothing is this host's")
	}

	marked, err := m.MarkResumeStatesRemoved(host, states...)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"up-1", "up-5"}, marked.MarkedUploads())
	require.Len(t, marked.Held, 1, "round 3: the stopped run's says to resume up-3, so its state is to be kept")
	assert.Equal(t, stopped, marked.Held[0].ID)
	assert.True(t, marked.Held[0].Stopped)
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

// TestMarkResumeStatesRemoved_KeepsTheStatesOfReservationsARunHolds is the
// #3046 review's, round 3: a run on this host that holds a reservation of
// a state's upload, renewing it or having stopped, as a crashed run's
// does, kept for what it stored, says to resume the upload. Its state is
// the caller's to keep (Held), and no reservation of its upload is marked,
// a left one included. Another host's, and one that lapsed, keep nothing.
func TestMarkResumeStatesRemoved_KeepsTheStatesOfReservationsARunHolds(t *testing.T) {
	store, _ := localTestStore(t)
	m := testManager(t, store, &bytes.Buffer{})
	host, _ := os.Hostname()
	at := time.Now().UTC().Add(-time.Hour)
	left := leftBy(t, store, "up-1", host, at, nil)
	stopped := leftBy(t, store, "up-1", host, at, func(r *budgetReservation) {
		r.Left, r.Expires, r.Keep = time.Time{}, at.Add(ReservationTTL), at.Add(LeftReservationTTL)
	})
	renewing := leftBy(t, store, "up-2", host, at, func(r *budgetReservation) {
		r.Left, r.Expires = time.Time{}, time.Now().Add(ReservationTTL)
	})
	leftBy(t, store, "up-3", "another-host", at, func(r *budgetReservation) {
		r.Left, r.Expires = time.Time{}, time.Now().Add(ReservationTTL)
	})
	mine3 := leftBy(t, store, "up-3", host, at, nil)
	leftBy(t, store, "up-4", host, at, func(r *budgetReservation) { // lapsed: neither live nor kept
		r.Left, r.Expires, r.Keep = time.Time{}, at.Add(time.Minute), time.Time{}
	})
	mine4 := leftBy(t, store, "up-4", host, at, nil)

	got, err := m.MarkResumeStatesRemoved(host, removedStates("up-1", "up-2", "up-3", "up-4")...)
	require.NoError(t, err)
	held := map[string]MarkedReservation{}
	for _, r := range got.Held {
		held[r.ID] = r
	}
	assert.Len(t, held, 2)
	assert.True(t, held[stopped].Stopped, "its run stopped renewing it")
	assert.Equal(t, at.Add(LeftReservationTTL), held[stopped].Until.UTC(), "kept for what it stored until then")
	assert.False(t, held[renewing].Stopped, "its run renews it")
	assert.True(t, got.HeldUpload("up-1"))
	assert.True(t, got.HeldUpload("up-2"))
	assert.ElementsMatch(t, []string{"up-3", "up-4"}, got.MarkedUploads())
	by := map[string]budgetReservation{}
	for _, r := range storedReservations(t, store) {
		by[r.ID] = r
	}
	assert.False(t, by[left].StateRemoved, "a run of up-1 on this host holds it, so its state is kept, and a resume can finish it")
	assert.True(t, by[mine3].StateRemoved, "another host's run holds nothing of this host's state")
	assert.True(t, by[mine4].StateRemoved, "a lapsed reservation holds nothing")
}

// TestMarkResumeStatesRemoved_AStateWithNoProjectMatchesOnUploadHostAndLocation
// is the #3046 review's, round 3: a state that records the upload's
// settings but no project, as one resumed with --project X does, says
// nothing of its project, so a reservation in X is marked, by its upload,
// host and location.
func TestMarkResumeStatesRemoved_AStateWithNoProjectMatchesOnUploadHostAndLocation(t *testing.T) {
	store, _ := localTestStore(t)
	m := testManager(t, store, &bytes.Buffer{})
	host, _ := os.Hostname()
	at := time.Now().UTC().Add(-time.Hour)
	inX := func(location string) func(*budgetReservation) {
		return func(r *budgetReservation) { r.Project, r.Location = "x", location }
	}
	here := leftBy(t, store, "up-1", host, at, inX("s3://b/up-1"))
	unlocated := leftBy(t, store, "up-1", host, at, inX(""))
	elsewhere := leftBy(t, store, "up-1", host, at, inX("s3://b/elsewhere"))
	otherHost := leftBy(t, store, "up-1", "another-host", at, inX("s3://b/up-1"))
	otherUpload := leftBy(t, store, "up-2", host, at, inX("s3://b/up-1"))

	_, err := m.MarkResumeStatesRemoved(host, RemovedResumeState{UploadID: "up-1", Location: "s3://b/up-1", Started: at.Add(-time.Hour)})
	require.NoError(t, err)
	by := map[string]budgetReservation{}
	for _, r := range storedReservations(t, store) {
		by[r.ID] = r
	}
	assert.True(t, by[here].StateRemoved, "of its upload, on this host, at its location, in any project")
	assert.True(t, by[unlocated].StateRemoved, "one that names no location")
	assert.False(t, by[elsewhere].StateRemoved, "at another location")
	assert.False(t, by[otherHost].StateRemoved, "another host's")
	assert.False(t, by[otherUpload].StateRemoved, "another upload's")
}

// TestUnmarkResumeStatesRemoved_ClearsOnlyItsOwnMarks is the #3046
// review's, round 3: `resume clean` marks a state's reservations before it
// removes the state, so a removal that fails clears them again, and the
// location a mark recorded, written back as read. A reservation marked
// otherwise, as a fallback resume's cleanup marks its own, is left marked.
func TestUnmarkResumeStatesRemoved_ClearsOnlyItsOwnMarks(t *testing.T) {
	store, _ := localTestStore(t)
	m := testManager(t, store, &bytes.Buffer{})
	host, _ := os.Hostname()
	at := time.Now().UTC().Add(-time.Hour)
	mine := leftBy(t, store, "up-1", host, at, nil)
	otherwise := leftBy(t, store, "up-2", host, at, func(r *budgetReservation) { r.StateRemoved, r.Location = true, "s3://b/p" })

	got, err := m.MarkResumeStatesRemoved(host, RemovedResumeState{UploadID: "up-1", Location: "s3://b/up-1"},
		RemovedResumeState{UploadID: "up-2"})
	require.NoError(t, err)
	require.Len(t, got.Marked, 1)
	assert.True(t, got.Marked[0].Location, "it recorded the state's location")
	require.NoError(t, m.UnmarkResumeStatesRemoved(got.Marked...))

	by := map[string]budgetReservation{}
	for _, r := range storedReservations(t, store) {
		by[r.ID] = r
	}
	assert.False(t, by[mine].StateRemoved, "its state is there, so a resume can finish it")
	assert.Empty(t, by[mine].Location, "as it was")
	assert.NotContains(t, string(by[mine].raw), "state_removed")
	assert.Regexp(t, `"later_field":\s*"kept"`, string(by[mine].raw), "written back as read")
	assert.True(t, by[otherwise].StateRemoved, "not this clean's mark")
	assert.NoError(t, m.UnmarkResumeStatesRemoved(got.Marked...), "nothing left to clear")
}

// TestUnmarkResumeStatesRemoved_LeavesATwinsOwnMark is the #3046 review,
// round 4, 2: the clear matched a mark by the reservation's own id and its
// upload's, and the store can hold twins with one id. A twin its own run's
// cleanup had marked was cleared with the one this clean marked, and said
// to resume an upload with no state. Only the reservation this clean
// marked, as it was then, is cleared.
func TestUnmarkResumeStatesRemoved_LeavesATwinsOwnMark(t *testing.T) {
	store, _ := localTestStore(t)
	m := testManager(t, store, &bytes.Buffer{})
	host, _ := os.Hostname()
	at := time.Now().UTC().Add(-time.Hour)
	id := leftBy(t, store, "up-1", host, at, nil)
	leftBy(t, store, "up-1", host, at.Add(-10*time.Minute), func(r *budgetReservation) {
		r.ID, r.StateRemoved, r.Location = id, true, "s3://b/up-1" // its run's cleanup marked it
	})

	got, err := m.MarkResumeStatesRemoved(host, RemovedResumeState{UploadID: "up-1", Location: "s3://b/up-1"})
	require.NoError(t, err)
	require.Len(t, got.Marked, 1, "the twin its run marked is marked already")
	require.NoError(t, m.UnmarkResumeStatesRemoved(got.Marked...))

	var twins []budgetReservation
	for _, r := range storedReservations(t, store) {
		if r.ID == id {
			twins = append(twins, r)
		}
	}
	require.Len(t, twins, 2)
	for _, r := range twins {
		if r.Left.Equal(at) {
			assert.False(t, r.StateRemoved, "this clean's mark is cleared")
			assert.Empty(t, r.Location, "with the location it recorded")
		} else {
			assert.True(t, r.StateRemoved, "the twin its own run's cleanup marked is left marked")
			assert.Equal(t, "s3://b/up-1", r.Location)
		}
	}
}

// rewrite has store's reservations with own id, of upload uploadID, made
// at made, written again with mod applied, as another writer would, field
// by field, keeping the fields it doesn't know.
func rewrite(t *testing.T, store localStore, id, uploadID string, made time.Time, mod func(fields map[string]any)) {
	t.Helper()
	rs := store.reservationStore()
	r, err := rs.loadReservations(context.Background())
	require.NoError(t, err)
	n := 0
	for i, res := range r.doc.Reservations {
		if res.ID != id || res.UploadID != uploadID || !res.Made.Equal(made) {
			continue
		}
		var fields map[string]any
		require.NoError(t, json.Unmarshal(res.raw, &fields))
		mod(fields)
		raw, err := json.Marshal(fields)
		require.NoError(t, err)
		var again budgetReservation
		require.NoError(t, json.Unmarshal(raw, &again))
		again.raw = raw
		r.doc.Reservations[i] = again
		n++
	}
	require.Equal(t, 1, n)
	require.NoError(t, rs.saveReservations(context.Background(), r.doc, r.token))
}

// TestUnmarkResumeStatesRemoved_ClearsAMarkOnAReservationWrittenSince is
// the #3046 review, round 5: the clear took the mark off only a reservation
// the same as it was read before the mark, byte for byte. One written again
// since, as a renewal writes its expiry, matched none, the mark stayed, and
// nothing said so. A mark is found by what tells twins apart and a write
// doesn't change: the reservation's own id, its upload's, its host, and
// when it was made. A twin its own run's cleanup marked keeps its mark.
func TestUnmarkResumeStatesRemoved_ClearsAMarkOnAReservationWrittenSince(t *testing.T) {
	store, _ := localTestStore(t)
	m := testManager(t, store, &bytes.Buffer{})
	host, _ := os.Hostname()
	at := time.Now().UTC().Add(-time.Hour)
	id := leftBy(t, store, "up-1", host, at, nil)
	leftBy(t, store, "up-1", host, at.Add(-10*time.Minute), func(r *budgetReservation) {
		r.ID, r.StateRemoved, r.Location = id, true, "s3://b/up-1" // its run's cleanup marked it
	})

	got, err := m.MarkResumeStatesRemoved(host, RemovedResumeState{UploadID: "up-1", Location: "s3://b/up-1"})
	require.NoError(t, err)
	require.Len(t, got.Marked, 1)
	rewrite(t, store, id, "up-1", at, func(f map[string]any) {
		f["expires"] = at.Add(LeftReservationTTL + time.Hour).Format(time.RFC3339Nano)
		f["note_a_later_release_wrote"] = "kept"
	})
	require.NoError(t, m.UnmarkResumeStatesRemoved(got.Marked...))

	for _, r := range storedReservations(t, store) {
		if r.ID != id {
			continue
		}
		if r.Made.Equal(at) {
			assert.False(t, r.StateRemoved, "this clean's mark is cleared, though its reservation was written since")
			assert.Empty(t, r.Location, "with the location it recorded")
			assert.Contains(t, string(r.raw), "note_a_later_release_wrote", "written back as read")
		} else {
			assert.True(t, r.StateRemoved, "the twin its own run's cleanup marked is left marked")
			assert.Equal(t, "s3://b/up-1", r.Location)
		}
	}
}

// TestUnmarkResumeStatesRemoved_SaysWhenAMarkCantBeFound is the review's
// round 5's last: a mark whose reservation can't be told apart any more,
// while one with its ids is still marked, isn't cleared, and the error
// names it, so a false mark is never silent.
func TestUnmarkResumeStatesRemoved_SaysWhenAMarkCantBeFound(t *testing.T) {
	store, _ := localTestStore(t)
	m := testManager(t, store, &bytes.Buffer{})
	host, _ := os.Hostname()
	at := time.Now().UTC().Add(-time.Hour)
	id := leftBy(t, store, "up-1", host, at, nil)

	got, err := m.MarkResumeStatesRemoved(host, RemovedResumeState{UploadID: "up-1"})
	require.NoError(t, err)
	require.Len(t, got.Marked, 1)
	rewrite(t, store, id, "up-1", at, func(f map[string]any) {
		f["made"] = at.Add(-time.Minute).Format(time.RFC3339Nano) // another reservation with its ids, in its place
	})
	err = m.UnmarkResumeStatesRemoved(got.Marked...)
	require.ErrorIs(t, err, ErrMarkNotCleared)
	assert.ErrorContains(t, err, id, "it names the reservation")
	assert.True(t, storedReservations(t, store)[0].StateRemoved)
}

// TestUnmarkResumeStatesRemoved_AMarkWhoseReservationIsGoneIsNoError is the
// #3046 review, round 6: the look for a mark left over, by a mark whose
// reservation is gone, found the twin another of the call's marks clears,
// still marked as it hadn't been yet, and the clear failed though each mark
// still there was cleared. A mark whose reservation is gone has nothing to
// clear.
func TestUnmarkResumeStatesRemoved_AMarkWhoseReservationIsGoneIsNoError(t *testing.T) {
	// 0: the first the clear looks for is gone, so its look for a mark
	// left over comes before the other's is cleared; 1: the last.
	for _, first := range []int{0, 1} {
		t.Run(fmt.Sprintf("mark %d gone", first), func(t *testing.T) {
			store, _ := localTestStore(t)
			m := testManager(t, store, &bytes.Buffer{})
			host, _ := os.Hostname()
			at := time.Now().UTC().Add(-time.Hour)
			id := leftBy(t, store, "up-1", host, at, nil)
			leftBy(t, store, "up-1", host, at.Add(-10*time.Minute), func(r *budgetReservation) { r.ID = id })

			got, err := m.MarkResumeStatesRemoved(host, RemovedResumeState{UploadID: "up-1"})
			require.NoError(t, err)
			require.Len(t, got.Marked, 2, "this clean marked both twins")
			rs := store.reservationStore()
			r, err := rs.loadReservations(context.Background())
			require.NoError(t, err)
			gone := slices.IndexFunc(r.doc.Reservations, func(res budgetReservation) bool { return got.Marked[first].is(res) })
			require.GreaterOrEqual(t, gone, 0)
			require.NoError(t, rs.saveReservations(context.Background(),
				reservationDoc{Reservations: slices.Delete(slices.Clone(r.doc.Reservations), gone, gone+1)}, r.token)) // released

			require.NoError(t, m.UnmarkResumeStatesRemoved(got.Marked...), "every mark still there is cleared")
			left := storedReservations(t, store)
			require.Len(t, left, 1)
			assert.False(t, left[0].StateRemoved, "the twin still there is cleared")
		})
	}
}
