package cost

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3002: nothing bounded a reservation's Expires or its Keep, so one dated
// far ahead, damaged or written by hand, was counted until that date, and
// the refusal it caused named neither it nor its date, nor a way on. One
// dated past what a gate writes is now counted as it was read, erring
// high, never dropped, and named, with its date and the commands that
// tell what its run stored and release it: in the gate's notes, in a cost
// budget's refusal and a volume quota's, and in GateReservations, which
// `budget status` prints. A resume that replaces one keeps it counted as
// long, as read, and is named in turn.

// far is a date far past any a gate writes.
var far = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)

// planted3002 is a reservation of project p's, of uploadID, holding loads,
// made at made, as a test writes it into a store.
func planted3002(uploadID string, made time.Time, loads []NewUpload) budgetReservation {
	rl := make([]reservedUpload, 0, len(loads))
	for _, u := range loads {
		rl = append(rl, reservedOf(u))
	}
	return budgetReservation{ID: newReservationID(), Holder: newReservationID(), Project: "p", UploadID: uploadID,
		Host: "other-host", Loads: [][]reservedUpload{rl}, Made: made, Expires: made.Add(ReservationTTL)}
}

// put3002 adds res to the reservations store holds.
func put3002(t *testing.T, store localStore, res budgetReservation) {
	t.Helper()
	rs := store.reservationStore()
	r, err := rs.loadReservations(context.Background())
	require.NoError(t, err)
	require.NoError(t, rs.saveReservations(context.Background(), reservationDoc{Reservations: append(r.doc.Reservations, res)},
		r.token))
}

// stored3002 is the reservation of store with id.
func stored3002(t *testing.T, store localStore, id string) budgetReservation {
	t.Helper()
	for _, r := range storedReservations(t, store) {
		if r.ID == id {
			return r
		}
	}
	require.FailNow(t, "no reservation "+id+" in the store")
	return budgetReservation{}
}

// assertNamed3002 asserts text names res as dated past what a gate writes,
// with until, when it is counted until, and what to check before it goes
// (#3058 review): for one its run holds, held, that run, and no release;
// for one its run left or stopped renewing, delete's dry run, as `budget
// status` gives it, before the release, and no reconcile, which lists no
// failed upload's chunks. Never a URL to fill in.
func assertNamed3002(t *testing.T, text string, res budgetReservation, until string, held bool) {
	t.Helper()
	name := "upload " + res.UploadID + "'s reservation " + res.ID + ", made at "
	require.Contains(t, text, name)
	text = text[strings.Index(text, name):] // its own line, not another's of it
	if end := strings.Index(text, "\n"); end >= 0 {
		text = text[:end]
	}
	assert.Contains(t, text, "by a run on other-host, is dated past what a gate writes: it is counted until "+until)
	assert.Contains(t, text, "It is counted as read, erring high")
	assert.NotContains(t, text, "budget reconcile")
	assert.NotContains(t, text, "s3://BUCKET/PREFIX")
	if held {
		assert.Contains(t, text, "Its run holds it and renews it: it is in flight on other-host, so check that run first")
		assert.Contains(t, text, "Don't release it while that run is in flight")
		assert.NotContains(t, text, ReleaseCommand(res.ID), "its run's next renewal writes it again")
		return
	}
	assert.Contains(t, text, "until it is released. Release it only once what its run stored is deleted or counted: "+
		"`cargoship budget status --global` says how to check that with delete's dry run")
}

func TestJudgeReservations_OneDatedPastWhatAGateWritesIsCountedAndNamed(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	made := now.Add(-time.Hour)
	slack := reservationDateSlack
	for _, tc := range []struct {
		name   string
		edit   func(r *budgetReservation)
		beyond time.Time // zero for one a gate dates
	}{
		{"a running upload's, renewed", func(r *budgetReservation) { r.Expires = now.Add(ReservationTTL) }, time.Time{}},
		{"a running upload's, at the slack", func(r *budgetReservation) { r.Expires = now.Add(ReservationTTL + slack) }, time.Time{}},
		{"a running upload's, past the slack", func(r *budgetReservation) { r.Expires = now.Add(ReservationTTL + slack + time.Minute) },
			now.Add(ReservationTTL + slack)},
		{"a running upload's, in 2099", func(r *budgetReservation) { r.Expires = far }, now.Add(ReservationTTL + slack)},
		{"a left one's, as left", func(r *budgetReservation) {
			r.Left, r.Stored, r.Expires = now, made, now.Add(LeftReservationTTL)
			r.Keep = r.Expires
		}, time.Time{}},
		{"a left one's, at the slack", func(r *budgetReservation) {
			r.Left, r.Stored, r.Expires = made, made, now.Add(LeftReservationTTL+slack)
		}, time.Time{}},
		{"a left one's, in 2099", func(r *budgetReservation) { r.Left, r.Stored, r.Expires, r.Keep = made, made, far, far },
			now.Add(LeftReservationTTL + slack)},
		{"a stopped one's, kept as a gate keeps it", func(r *budgetReservation) {
			r.Stored, r.Expires, r.Keep = made, now.Add(-time.Minute), now.Add(LeftReservationTTL)
		}, time.Time{}},
		{"a stopped one's, kept until 2099", func(r *budgetReservation) {
			r.Stored, r.Expires, r.Keep = made, now.Add(-time.Minute), far
		}, now.Add(LeftReservationTTL + slack)},
		{"a running upload's, kept until 2099", func(r *budgetReservation) {
			r.Stored, r.Expires, r.Keep = made, now.Add(ReservationTTL), far
		}, now.Add(LeftReservationTTL + slack)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := planted3002("u-3002", made, smallLoad)
			tc.edit(&res)
			live, notes, err := judgeReservations([]budgetReservation{res}, now, true, true)
			require.NoError(t, err)
			require.Len(t, live, 1, "counted as read, never dropped")
			assert.Equal(t, res.until(), live[0].until(), "counted until its date, as read")
			assert.Equal(t, tc.beyond, live[0].beyond)
			assert.Equal(t, tc.beyond, gateReservationOf(live[0]).DatedBeyond)
			joined := strings.Join(notes, "\n")
			if tc.beyond.IsZero() {
				assert.NotContains(t, joined, "dated past")
				return
			}
			require.Len(t, notes, 1, "the gate names it: %v", notes)
			assertNamed3002(t, notes[0], res, res.until().UTC().Format("2006-01-02 15:04 UTC"), res.Left.IsZero() && !live[0].stopped)
			assert.Contains(t, notes[0], "where a gate dates one like it no later than "+tc.beyond.Format("2006-01-02 15:04 UTC"))
		})
	}
}

// TestJudgeReservations_AStoreWithNoClockGivesWritersClocksADay is the
// #3058 review's: a local or NFS store has no clock of its own, so each
// writer dates its reservations by its own clock, which may be minutes or
// hours off this host's. Its slack is a day (unclockedDateSlack), which a
// clock set to the wrong zone, up to 14 hours off, stays within, and a date
// damaged or written by hand, as 2099, is still past.
func TestJudgeReservations_AStoreWithNoClockGivesWritersClocksADay(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	made := now.Add(-time.Hour)
	for _, tc := range []struct {
		name   string
		edit   func(r *budgetReservation)
		beyond time.Time
	}{
		{"a running upload's, by a writer 20 minutes ahead", func(r *budgetReservation) {
			r.Made, r.Expires = now.Add(20*time.Minute), now.Add(20*time.Minute+ReservationTTL)
		}, time.Time{}},
		{"a left one's, by a writer 20 minutes ahead", func(r *budgetReservation) {
			r.Made, r.Left, r.Stored = now.Add(20*time.Minute), now.Add(20*time.Minute), now.Add(20*time.Minute)
			r.Expires, r.Keep = r.Left.Add(LeftReservationTTL), r.Left.Add(LeftReservationTTL)
		}, time.Time{}},
		{"a running upload's, by a writer 14 hours ahead", func(r *budgetReservation) {
			r.Made, r.Expires = now.Add(14*time.Hour), now.Add(14*time.Hour+ReservationTTL)
		}, time.Time{}},
		{"a running upload's, past the slack", func(r *budgetReservation) {
			r.Expires = now.Add(ReservationTTL + unclockedDateSlack + time.Minute)
		}, now.Add(ReservationTTL + unclockedDateSlack)},
		{"a left one's, in 2099", func(r *budgetReservation) { r.Left, r.Stored, r.Expires, r.Keep = made, made, far, far },
			now.Add(LeftReservationTTL + unclockedDateSlack)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := planted3002("u-3058", made, smallLoad)
			tc.edit(&res)
			live, notes, err := judgeReservations([]budgetReservation{res}, now, true, false)
			require.NoError(t, err)
			require.Len(t, live, 1)
			assert.Equal(t, tc.beyond, live[0].beyond)
			if tc.beyond.IsZero() {
				assert.NotContains(t, strings.Join(notes, "\n"), "dated past")
			}
		})
	}
}

// TestReserveUploads_ARefusalNamesAReservationDatedPastWhatAGateWrites is
// #3002's repro: a reservation a run left, dated 2099, refused every gate,
// however small, and the refusal named neither it nor a way on. It names
// it now, and its release lets the gate through.
func TestReserveUploads_ARefusalNamesAReservationDatedPastWhatAGateWrites(t *testing.T) {
	store := reservedLifetimeBudget(t, 5)
	made := time.Now().UTC().Add(-time.Hour)
	res := planted3002("u-left-3002", made, bigLoad)
	res.Left, res.Stored, res.Expires, res.Keep = made, made, far, far
	put3002(t, store, res)

	m := testManager(t, store, &bytes.Buffer{})
	h, err := m.ReserveWindowBudgets("p", "", smallLoad)
	require.Error(t, err, "its 300 GiB alone, about $5.56, are over $5")
	require.Nil(t, h)
	var over *BudgetExceededError
	require.ErrorAs(t, err, &over)
	text := err.Error()
	assertNamed3002(t, text, res, "2099-01-01 00:00 UTC", false)
	assert.Contains(t, text, "`cargoship budget status --global` shows each, with until when it is counted")
	require.Len(t, over.Projection.ReservedBeyond, 1)
	assert.Equal(t, res.ID, over.Projection.ReservedBeyond[0].ID)

	released, _, err := m.ReleaseReservations(res.ID)
	require.NoError(t, err)
	require.Len(t, released, 1)
	h, err = testManager(t, store, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err, "once it is released, the gate lets the upload through")
	require.NoError(t, h.Release())
}

func TestReserveUploads_AGateItLetsThroughNotesAReservationDatedPastWhatAGateWrites(t *testing.T) {
	store := reservedLifetimeBudget(t, 1000)
	made := time.Now().UTC().Add(-time.Hour)
	res := planted3002("u-held-3002", made, smallLoad)
	res.Expires = far
	put3002(t, store, res)

	h, err := testManager(t, store, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	defer func() { _ = h.Release() }()
	notes := strings.Join(h.Notes(), "\n")
	assertNamed3002(t, notes, res, "2099-01-01 00:00 UTC", true)
	assert.True(t, stored3002(t, store, res.ID).Expires.Equal(far), "the gate's write keeps it as read")
}

func TestReserveUploads_AVolumeQuotaRefusalNamesAReservationDatedPastWhatAGateWrites(t *testing.T) {
	store := volumeQuota(t, 100, 10)
	made := time.Now().UTC().Add(-time.Hour)
	res := planted3002("u-volume-3002", made, volumeLoad(95))
	res.VolumeBytes, res.Expires = 95*gib, far
	put3002(t, store, res)

	_, err := gateVolume(t, store, &pinnedClock{at: time.Now().UTC()}, "p", 1)
	overVolume(t, err)
	assertNamed3002(t, err.Error(), res, "2099-01-01 00:00 UTC", true)
	assert.Contains(t, err.Error(), "`cargoship budget status --global` shows each, with until when it is counted")
}

func TestGateReservations_MarksOneDatedPastWhatAGateWrites(t *testing.T) {
	store := reservedLifetimeBudget(t, 1000)
	made := time.Now().UTC().Add(-time.Hour)
	res := planted3002("u-status-3002", made, smallLoad)
	res.Left, res.Stored, res.Expires, res.Keep = made, made, far, far
	put3002(t, store, res)
	h, err := testManager(t, store, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	defer func() { _ = h.Release() }()

	rs, err := testManager(t, store, &bytes.Buffer{}).GateReservations("p", false)
	require.NoError(t, err)
	require.Len(t, rs, 2)
	for _, r := range rs {
		if r.ID == res.ID {
			assert.False(t, r.DatedBeyond.IsZero(), "status shows it dated past what a gate writes")
			assert.True(t, r.DatedBeyond.Before(far))
			continue
		}
		assert.True(t, r.DatedBeyond.IsZero(), "a gate's own is dated as a gate dates it")
	}
}

// TestReserveUploads_AResumeOfOneDatedPastWhatAGateWritesIsNamedToo: a
// resume's gate replaces a left reservation of its upload and keeps what
// it held counted as long as it was (inheriting, #2880 review, round 15),
// as read, so other gates name the resume's reservation in turn, and it
// is never dated past what a gate writes unnamed.
func TestReserveUploads_AResumeOfOneDatedPastWhatAGateWritesIsNamedToo(t *testing.T) {
	store := reservedLifetimeBudget(t, 1000)
	made := time.Now().UTC().Add(-time.Hour)
	res := planted3002("u-resume-3002", made, smallLoad)
	res.Left, res.Stored, res.Expires, res.Keep = made, made, far, far
	put3002(t, store, res)

	holds, err := testManager(t, store, &bytes.Buffer{}).ReserveUploads("p", HoldRequest{UploadID: res.UploadID,
		Loads: [][]NewUpload{smallLoad}})
	require.NoError(t, err)
	require.Len(t, holds, 1)
	resume := holds[0]
	defer func() { _ = resume.Release() }()
	assert.NotContains(t, reservationsIn(t, store), res.ID, "the resume's gate replaced it")
	assert.True(t, stored3002(t, store, resume.ID()).Keep.Equal(far), "kept as long as the one it replaced, as read")

	h, err := testManager(t, store, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	defer func() { _ = h.Release() }()
	notes := strings.Join(h.Notes(), "\n")
	assert.Contains(t, notes, "upload "+res.UploadID+"'s reservation "+resume.ID()+", made at ")
	assert.Contains(t, notes, "is dated past what a gate writes: it is counted until 2099-01-01 00:00 UTC")
	assert.Contains(t, notes, "it is in flight on ", "the resume holds it: #3058 review, no release while it runs")
	assert.NotContains(t, notes, ReleaseCommand(resume.ID()))
}

// TestReserveUploads_WritersMinutesApartOnALocalStoreArentNamed is the
// #3058 review's: a local or NFS store has no clock of its own, so each
// writer dates its reservations by its own clock, and one 20 minutes
// ahead of this host's was named as dated past what a gate writes, with
// the commands that release it, while its run held it. Such a store gives
// a day's slack (unclockedDateSlack).
func TestReserveUploads_WritersMinutesApartOnALocalStoreArentNamed(t *testing.T) {
	store := reservedLifetimeBudget(t, 1000)
	ahead := time.Now().UTC().Add(20 * time.Minute)
	held := planted3002("u-ahead-held", ahead, smallLoad)
	put3002(t, store, held)
	left := planted3002("u-ahead-left", ahead, smallLoad)
	left.Left, left.Stored, left.Expires, left.Keep = ahead, ahead, ahead.Add(LeftReservationTTL), ahead.Add(LeftReservationTTL)
	put3002(t, store, left)

	h, err := testManager(t, store, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	defer func() { _ = h.Release() }()
	assert.NotContains(t, strings.Join(h.Notes(), "\n"), "dated past")
	rs, err := testManager(t, store, &bytes.Buffer{}).GateReservations("p", false)
	require.NoError(t, err)
	require.Len(t, rs, 3)
	for _, r := range rs {
		assert.True(t, r.DatedBeyond.IsZero(), "%s is dated as its writer's clock dates it", r.UploadID)
	}
}
