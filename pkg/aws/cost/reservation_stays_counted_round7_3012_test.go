package cost

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
)

// #3044 review, round 7. A completed upload's hold that its own record
// doesn't settle, as it holds what a run of the upload may have stored after
// that record (Uncounted), or as no record its run could read counts the
// upload in its project (RecordedApart), had its end give a reconcile, an
// adopt and a release, each of which left a path that errs low; its
// reservation, left, carried no mark of it, so `budget status` gave the
// default ways on, a release among them. Its reservation now stays counted,
// erring high, until it lapses or a later run of the upload records it and
// settles it, and each place says only that: no reconcile, adopt or
// release. And an uncounted hold whose location its run gave kept the
// record's spelling in its place, though s3://b//p and s3://b/p, which share
// a key, are different roots (#2141).

// TestStaysCountedText_SaysItStaysCountedAndWhereToSeeIt pins the one text:
// what is held, that it stays counted, erring high, why, the time it lapses
// at, and `budget status` of its project, quoted for a shell, or --global
// for none; no way on that removes it, nor a resume of an upload complete.
func TestStaysCountedText_SaysItStaysCountedAndWhereToSeeIt(t *testing.T) {
	until := time.Date(2027, 1, 6, 12, 30, 0, 0, time.UTC)
	global := "`cargoship budget status --global`"
	named := func(sep, project string) string {
		return "`cargoship budget status" + sep + shellarg.Quote(project) + "` shows it, or " + global + " where project " +
			project + " has no budget of its own"
	}
	for _, tc := range []struct {
		name, project, why string
		because, status    string
	}{
		{"stored after its record", "p", StoredAfterRecord, "a run of it may have stored data after the record that counts it",
			named(" ", "p")},
		{"no record in its project", "p", NoRecordInProject, "no record of it that its run could read counts it in project p",
			named(" ", "p")},
		{"a project a shell splits", "my lab", NoRecordInProject, "counts it in project my lab", named(" ", "my lab")},
		{"a project that reads as a flag", "-p", StoredAfterRecord, "after the record that counts it", named(" -- ", "-p")},
		{"no project", "", NoRecordInProject, "no record of it that its run could read counts it, ", global + " shows it"},
		{"a cause a later release wrote", "p", "some_later_cause", "its run's record of it doesn't settle it",
			named(" ", "p")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := StaysCountedText(tc.project, "up-1", tc.why, until)
			assertInOrder(t, text, "upload up-1 is complete", "its budget reservation", "what its runs stored",
				"stays counted, erring high", tc.because, "until it lapses at 2027-01-06 12:30 UTC",
				"a later run of the upload records it and settles it", tc.status)
			assert.True(t, strings.HasSuffix(text, tc.status), text)
			for _, way := range []string{"release", "reconcile", "adopt", "delete", "resume", "BUCKET"} {
				assert.NotContains(t, text, way, "no way on but to see it: %s", text)
			}
		})
	}
}

// TestBudgetHold_ItsOwnRecordThatDoesntSettleItMarksItsReservation pins, on
// both stores, that a completed upload's hold its run's record, or one it
// found, doesn't settle is left marked so, for `budget status`, a refusal
// and --json, with why: what a run may have stored after a record of the
// upload in its project, or no record of it there the run could read.
func TestBudgetHold_ItsOwnRecordThatDoesntSettleItMarksItsReservation(t *testing.T) {
	forEachSettleStore(t, 0, func(t *testing.T, s settleStore) {
		s.quota(t, 200)
		for _, tc := range []struct {
			name, upload string
			found        bool // a record its run could read
			why          string
		}{
			{"a record of it in its project, after which its run stored", "up-a", true, StoredAfterRecord},
			{"no record of it its run could read", "up-n", false, NoRecordInProject},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h, err := s.gate(t, tc.upload, 10)
				require.NoError(t, err)
				require.NoError(t, h.Stored())
				var rec UploadRecord
				if tc.found {
					rec = s.record(t, tc.upload, 10, "s3://b/p")
					require.True(t, rec.Found())
				}
				assert.False(t, h.CountedByRecord(rec), "its run stored data, maybe after the record")
				left, err := h.End()
				require.NoError(t, err)
				require.True(t, left)
				held, err := s.manager(t).GateReservations("p", false)
				require.NoError(t, err)
				var marked []string
				for _, r := range held {
					if r.UploadID == tc.upload {
						marked = append(marked, r.StaysCounted)
						assert.True(t, r.Completed.IsZero(), "a record was made: this isn't one whose record failed")
					}
				}
				assert.Equal(t, []string{tc.why}, marked, "%+v", held)
			})
		}
	})
}

// TestBudgetHold_UncountedKeepsTheLocationItsRunGave is the review's
// finding 5, on both stores: a hold whose run gave its location, a rooted
// one, s3://b//p, whose data is under /p/uploads/ (#2141), marked uncounted
// by its upload's record at s3://b/p, which shares its key, kept the
// record's spelling in its place, and its reservation then named the other
// root. It keeps its own; one whose run gave none takes the record's
// (TestBudgetHold_UncountedAtARootedLocationKeepsTheRecordsSpelling).
func TestBudgetHold_UncountedKeepsTheLocationItsRunGave(t *testing.T) {
	forEachSettleStore(t, 0, func(t *testing.T, s settleStore) {
		s.quota(t, 200)
		h, err := s.gate(t, "up-1", 60)
		require.NoError(t, err)
		h.Unresumable("s3://b//p") // a migration's, whose run gives its location before the record
		require.NoError(t, h.Stored())
		rec := s.record(t, "up-1", 10, "s3://b/p")
		require.True(t, rec.Found())
		assert.False(t, h.CountedByRecord(rec), "its run stored data, maybe after the record")
		require.True(t, h.Uncounted(), "a record of its upload, in its project, at its location's key")
		assert.Equal(t, "s3://b//p", h.Location(), "the root its run gave")
		left, err := h.End()
		require.NoError(t, err)
		require.True(t, left)
		held, err := s.manager(t).GateReservations("p", false)
		require.NoError(t, err)
		require.Len(t, held, 1)
		assert.Equal(t, "s3://b//p", held[0].Location, "its reservation names the root its run stored under")
	})
}

// TestBudgetHold_AMarkedReservationIsntInheritedByOneThatTakesItIn pins
// that a later run's reservation of the upload that takes in one left
// marked doesn't take the mark: its own record settles it, or its own end
// marks it.
func TestBudgetHold_AMarkedReservationIsntInheritedByOneThatTakesItIn(t *testing.T) {
	forEachSettleStore(t, 0, func(t *testing.T, s settleStore) {
		s.quota(t, 200)
		h, err := s.gate(t, "up-1", 10)
		require.NoError(t, err)
		require.NoError(t, h.Stored())
		assert.False(t, h.CountedByRecord(UploadRecord{}))
		left, err := h.End()
		require.NoError(t, err)
		require.True(t, left)
		later, err := s.gate(t, "up-1", 10)
		require.NoError(t, err)
		require.NoError(t, later.Stored())
		held, err := s.manager(t).GateReservations("p", false)
		require.NoError(t, err)
		require.Len(t, held, 1, "the later run's replaces it")
		assert.Empty(t, held[0].StaysCounted, "%+v", held[0])
		assert.True(t, held[0].Left.IsZero(), "the later run's, in flight")
		require.NoError(t, later.Release())
	})
}

// TestLeftReservationText_AMarkedReservationStaysCounted pins that a
// refusal says of a marked reservation, left or stopped, only that it
// stays counted (StaysCountedText): no resume, delete or release.
func TestLeftReservationText_AMarkedReservationStaysCounted(t *testing.T) {
	at := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	r := GateReservation{UploadID: "up-1", ID: "r1", Project: "p", Host: "h", Made: at.Add(-time.Hour), Left: at,
		Expires: at.Add(LeftReservationTTL), Location: "s3://b/p", StaysCounted: StoredAfterRecord}
	stays := StaysCountedText("p", "up-1", StoredAfterRecord, r.CountedUntil())
	assert.Equal(t, stays, leftReservationText(r))
	stopped := r
	stopped.Left, stopped.Stopped, stopped.Expires, stopped.Keep = time.Time{}, true, at, at.Add(LeftReservationTTL)
	text := StoppedReservationText(stopped)
	assertInOrder(t, text, "the run stopped renewing it", StaysCountedText("p", "up-1", StoredAfterRecord, stopped.CountedUntil()))
	for _, way := range []string{"budget release", "resume", "delete"} {
		assert.NotContains(t, text, way, text)
	}
}
