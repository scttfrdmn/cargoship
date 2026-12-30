package cost

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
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
// (#3058 review): for one its run holds, held, that run, and no release
// while it runs; then, round 3, once no run holds it, as no gate ends it
// (a resume doesn't replace it, and its upload's id keeps it), the checks
// `budget release --help` gives, and its release by its own id. For one
// its run left or stopped renewing, the ways on `budget status` gives for
// how its run ended, with their checks, before the release, and, round 3,
// never delete's dry run by name, which a completed one's aren't. No
// reconcile as the check, which lists no failed upload's chunks, and,
// round 4, a URL to fill in only after where to find what goes in it.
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
	assert.NotContains(t, text, "delete's dry run")
	// Round 4: a reconcile only to record an upload a dry run of its delete
	// says completed, and a placeholder only after where to find what goes
	// in it, as a resumable run's reservation records no location.
	if i := strings.Index(text, "budget reconcile"); i >= 0 {
		assert.Greater(t, i, strings.Index(text, "`Will delete upload: "+res.UploadID+"` means it did: record it"), text)
	}
	if i := strings.Index(text, "s3://BUCKET/PREFIX"); i >= 0 {
		assert.Greater(t, i, strings.Index(text, "Its reservation records no location, so first find where the upload is "+
			"stored"), text)
	}
	if held {
		assert.Contains(t, text, "Its run holds it, as the store says. A run that still runs renews it within 15 minutes, "+
			"which dates its expiry again when its write lands, and its end releases it or leaves it: check that run first. "+
			"While cargoship still runs upload "+res.UploadID+" on other-host, don't release it")
		assertInOrder(t, text, "check that run first", "Only once no run on other-host holds it",
			"is its run gone, without leaving it, as one that died is, and nothing ends it: a resume of its upload doesn't "+
				"replace a reservation dated as held, and a release by the upload's ID keeps it",
			"after the checks `cargoship budget release --help` gives",
			"`"+ReleaseCommand(res.ID)+"`, its own ID, removes the reservation")
		assert.NotContains(t, text, "`"+ReleaseCommand(res.UploadID)+"`", "a release by its upload's id keeps it")
		return
	}
	assert.Contains(t, text, "until it is released. Release it only once what its run stored is deleted or counted: "+
		"`cargoship budget status --global` gives the ways on for how its run ended, each with its checks first")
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
			live, notes, err := judgeReservations([]budgetReservation{res}, now, true, true, nil)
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
			live, notes, err := judgeReservations([]budgetReservation{res}, now, true, false, nil)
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
	// The resume holds it: #3058 review, no release while it runs; round 3,
	// its own id's release only once no run holds it.
	assertInOrder(t, notes, "While cargoship still runs upload "+res.UploadID+" on ", "don't release it",
		"Only once no run on ", "`"+ReleaseCommand(resume.ID())+"`, its own ID, removes the reservation")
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

// TestDatedBeyondText_EveryStepItNamesCanRun is the #3058 review's, rounds
// 3 and 4, over each state a reservation dated past what a gate writes can
// be in: held, left or stopped; naming its upload or not; its upload
// completed or not; its location recorded or not. Every step the text
// names must run in that state. Round 3: one held, dated far ahead, never
// stops being held, so once its run is gone nothing ended it, and the text
// gave no way on; and a left one's check was "delete's dry run", which
// status gives no completed upload. Round 4: its run was taken for gone
// on a reading of the expiry at once, which a live run's hand-dated expiry
// meets; one that names no upload was promised checks, and a resume or a
// delete, that need its upload's ID; and one whose location is recorded
// was given no command at it.
func TestDatedBeyondText_EveryStepItNamesCanRun(t *testing.T) {
	at := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	noLocation := "records no location, so first find where the upload is stored: the destination its run was given, as " +
		"that run's command or its log names it"
	for _, state := range []string{"held", "left", "stopped"} {
		for _, named := range []bool{true, false} {
			for _, completed := range []bool{false, true} {
				for _, located := range []bool{true, false} {
					r := GateReservation{ID: "r1", Project: "p", Host: "h", Made: at, Expires: far,
						DatedBeyond: at.Add(ReservationTTL + reservationDateSlack)}
					switch state {
					case "left":
						r.Left, r.Keep, r.DatedBeyond = at, far, at.Add(LeftReservationTTL+reservationDateSlack)
					case "stopped":
						r.Stopped, r.Expires, r.Keep = true, at.Add(-time.Minute), far
						r.DatedBeyond = at.Add(LeftReservationTTL + reservationDateSlack)
					}
					if named {
						r.UploadID = "up-1"
					}
					if completed {
						r.Completed = at
					}
					location := ""
					if located {
						r.Location, location = "s3://b/p", "s3://b/p"
					}
					name := fmt.Sprintf("%s, named %v, completed %v, located %v", state, named, completed, located)
					t.Run(name, func(t *testing.T) {
						text := DatedBeyondText(r)
						assert.NotContains(t, text, "  ", "one text, of whole sentences")
						assert.NotContains(t, text, "delete's dry run")
						assert.NotContains(t, text, "`cargoship budget release up-1`",
							"its own id releases it, held or not; a held one, its upload's keeps")
						// A placeholder only after where to find what goes in it.
						if first := strings.Index(text, "s3://BUCKET/PREFIX"); first >= 0 {
							assert.False(t, located, "a recorded location gives the real command")
							lead := strings.Index(text, noLocation)
							assert.GreaterOrEqual(t, lead, 0, text)
							assert.Less(t, lead, first, "where to find it, before a command to put it in")
						}
						if state == "held" {
							// Round 4: by the date it shows a renewal's time later. Round 5: which
							// only says no renewal landed, as a run that can't reach the store's
							// doesn't: only its host says its run is gone, and every way on is
							// after that.
							assertInOrder(t, text, "If `cargoship budget status --global`, 15 minutes from now or later, "+
								"still shows it renewed until 2099-01-01 00:00 UTC, no renewal of it has landed: its run is "+
								"gone, or can't reach the budget store (its writes denied, cut off or failing), which looks the "+
								"same from here, so go and check on h. Only once no run on h holds it is its run gone",
								"`cargoship budget release r1`")
							assert.NotContains(t, text, ", or `cargoship budget status --global`", "not a way on of its own")
							assert.NotContains(t, text, "on an S3 store")
							for _, step := range []string{"cargoship resume", "--dry-run", "budget reconcile", "budget release r1"} {
								if i := strings.Index(text, step); i >= 0 {
									assert.Greater(t, i, strings.Index(text, "Only once no run on h holds it"), step)
								}
							}
						}
						switch {
						case !named:
							assert.Contains(t, text, "Its run named no upload, so no resume, and no dry run of a delete, "+
								"can look at what it stored, if anything")
							assert.Contains(t, text, "that run's own warning, its output or its log, on h,")
							assert.NotContains(t, text, "cargoship resume")
							assert.NotContains(t, text, "--dry-run")
							assert.NotContains(t, text, "budget reconcile")
							assert.NotContains(t, text, "budget release --help", "its checks all need the upload's ID")
							assert.NotContains(t, text, "recorded", "status tells one that names no upload by that first")
							if located {
								assert.Contains(t, text, "it was storing under s3://b/p")
							}
							assert.Contains(t, text, "`cargoship budget release r1` removes it")
						case completed:
							assert.NotContains(t, text, "cargoship resume", "a completed upload has nothing to resume")
							assert.NotContains(t, text, "`cargoship delete", "it completed: its way on is its record")
							assertInOrder(t, text, "Its upload completed at 2026-12-29 12:00 UTC, but no record counts it: "+
								"record it, not delete it",
								"`"+reconcileCommand("p", cmp.Or(location, "s3://BUCKET/PREFIX"), " --adopt")+"` is a dry run of "+
									"its record, which writes nothing: check that it reports upload up-1 `adopted`",
								"then `"+reconcileCommand("p", cmp.Or(location, "s3://BUCKET/PREFIX"), " --adopt --apply")+
									"` records it",
								"`cargoship budget release r1`, its own ID, removes the reservation")
						case state == "held":
							assertInOrder(t, text, "Resuming it on h (`cargoship resume up-1`) finishes it",
								"`"+CheckUploadCommand(location, "up-1")+"` tells whether it completed",
								"`Will delete upload: up-1` means it did: record it, not delete it",
								"(`"+DeleteUploadCommand(location, "up-1")+"`), after the checks `cargoship budget release "+
									"--help` gives",
								"`cargoship budget release r1`, its own ID, removes the reservation")
						default: // status gives its ways on, at its location, with its checks
							assert.Contains(t, text, "Release it only once what its run stored is deleted or counted: "+
								"`cargoship budget status --global` gives the ways on for how its run ended, each with "+
								"its checks first")
						}
					})
				}
			}
		}
	}
	t.Run("a completed one checked against no project", func(t *testing.T) {
		r := GateReservation{ID: "r1", UploadID: "up-1", Host: "h", Made: at, Expires: far, Completed: at, Location: "s3://b/p",
			DatedBeyond: at.Add(ReservationTTL + reservationDateSlack)}
		assertInOrder(t, DatedBeyondText(r), "t was checked against no project, so give the project to record it in, in "+
			"place of PROJECT", "`cargoship budget reconcile PROJECT --location s3://b/p --adopt`")
	})
}

// TestReserveUploads_ARefusalGivesADatedPastCompletedOneOneRecord is the
// #3058 review's, round 5: for a left reservation dated past what a gate
// writes, of an upload that completed, the refusal gave DatedBeyondText's
// record, its dry run first, and then leftReservationText's, whose way
// on differs (on this branch, --apply with no dry run, and the release by
// the upload's id). It gives one, the dry run first, and so for one whose
// run named no upload, one release.
func TestReserveUploads_ARefusalGivesADatedPastCompletedOneOneRecord(t *testing.T) {
	for name, mod := range map[string]func(*budgetReservation){
		"completed": func(r *budgetReservation) { r.Completed, r.Location = r.Made, "s3://b/p" },
		"unnamed":   func(r *budgetReservation) { r.UploadID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			store := reservedLifetimeBudget(t, 5)
			made := time.Now().UTC().Add(-time.Hour)
			res := planted3002("u-done-3002", made, bigLoad)
			res.Left, res.Stored, res.Expires, res.Keep = made, made, far, far
			mod(&res)
			put3002(t, store, res)

			_, err := testManager(t, store, &bytes.Buffer{}).ReserveWindowBudgets("p", "", smallLoad)
			require.Error(t, err)
			text := err.Error()
			if name == "unnamed" {
				assert.Equal(t, 1, strings.Count(text, ReleaseCommand(res.ID)), "one release:\n%s", text)
				assert.Contains(t, text, "Its run named no upload")
				return
			}
			assert.Equal(t, 2, strings.Count(text, "budget reconcile"), "one record, its dry run and its --apply:\n%s", text)
			assertInOrder(t, text, "`"+reconcileCommand("p", "s3://b/p", " --adopt")+"` is a dry run of its record",
				"then `"+reconcileCommand("p", "s3://b/p", " --adopt --apply")+"` records it")
			assert.NotContains(t, text, "`"+ReleaseCommand(res.UploadID)+"`", "its own id's release, the one it gives")
		})
	}
}

// TestReserveUploads_AVolumeRefusalGivesEachDatedPastOneOneSetOfSteps is
// the #3058 review's, round 6: a volume quota's refusal, as a cost
// budget's did before round 5, gave a left or stopped reservation dated
// past what a gate writes, of an upload that completed or of a run that
// named no upload, leftReservationText's ways on as well as
// DatedBeyondText's (for the completed one, --apply with no dry run, and
// the release by the upload's id). It gives each one set: the completed
// one's record, its dry run first, and the unnamed one's release.
func TestReserveUploads_AVolumeRefusalGivesEachDatedPastOneOneSetOfSteps(t *testing.T) {
	for _, kind := range []string{"left", "stopped"} {
		t.Run(kind, func(t *testing.T) {
			store := volumeQuota(t, 100, 10)
			made := time.Now().UTC().Add(-time.Hour)
			done := planted3002("u-done-3002", made, volumeLoad(50))
			done.VolumeBytes, done.Completed, done.Location = 50*gib, made, "s3://b/p"
			unnamed := planted3002("", made, volumeLoad(40))
			unnamed.VolumeBytes = 40 * gib
			for _, r := range []*budgetReservation{&done, &unnamed} {
				r.Stored, r.Keep = made, far
				if kind == "left" {
					r.Left, r.Expires = made, far
				}
				put3002(t, store, *r)
			}

			_, err := gateVolume(t, store, &pinnedClock{at: time.Now().UTC()}, "p", 1)
			overVolume(t, err)
			text := err.Error()
			assert.Equal(t, 2, strings.Count(text, "budget reconcile"), "one record, its dry run and its --apply:\n%s", text)
			assertInOrder(t, text, "`"+reconcileCommand("p", "s3://b/p", " --adopt")+"` is a dry run of its record",
				"then `"+reconcileCommand("p", "s3://b/p", " --adopt --apply")+"` records it")
			assert.NotContains(t, text, "`"+ReleaseCommand(done.UploadID)+"`", "its own id's release, the one it gives")
			assert.Equal(t, 1, strings.Count(text, ReleaseCommand(done.ID)), "the completed one's one release:\n%s", text)
			assert.Equal(t, 1, strings.Count(text, ReleaseCommand(unnamed.ID)), "the unnamed one's one release:\n%s", text)
			assert.Contains(t, text, "Its run named no upload")
		})
	}
}
