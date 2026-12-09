package cost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #2036's acceptance: the mixed_projects (d) hold of #1979 (round 3, point
// 4), settled by a re-attribute.

// storedAt is the bytes l's entries count at t, in every project: what
// they store then, from when each accrues (a continuation from when it took
// its entry's data over).
func storedAt(l AccrualLedger, t time.Time) int64 {
	var sum int64
	for i := range l.Entries {
		if t.Before(l.Entries[i].accrueFrom()) {
			continue
		}
		spans, _ := l.Entries[i].timeline()
		for _, s := range spans {
			if !t.Before(s.from) && (s.to.IsZero() || t.Before(s.to)) {
				sum += s.bytes
			}
		}
	}
	return sum
}

// dHold is the (d) hold: p's "pm", a GiB of STANDARD at movedTo, whose data
// a lifecycle rule moved into GLACIER there, and q's "q1", a GiB of GLACIER
// at testLocation, moved to movedTo too, so all of "up-a" there is GLACIER,
// 2 GiB, copied there copied.
func dHold(copied time.Time) ([]AccrualEntry, []ReconcileListing) {
	pm := locatedEntry("pm", "p", config.StorageClassStandard, gib, gib, 1)
	pm.UploadID, pm.Location = "up-a", movedTo
	return []AccrualEntry{twoProjectsAt()[1], pm}, movedFrom(movedUploadAt(dataIn("GLACIER", 2*gib, 2), copied, copied))
}

// TestPlanReconcile_AReattributeSettlesTheMixedProjectsHold: in the (d)
// hold, no run books the GLACIER at movedTo, which pm or q1 may stand for,
// so pm stays open, mixed_projects, and q1 moved, and the reason names the
// way out: re-attributing pm to q at TIME makes all of the upload's open
// entries q's. q's next run then closes q1 as gone, since movedTo is no
// longer where its data may have been moved, a q entry being recorded
// there, and books the continuation's class change into GLACIER, both GiB,
// at its snapshot; a run after that books nothing. The hold is gone,
// nothing is counted twice (the ledger stores 2 GiB throughout, as S3
// does), and the class is STANDARD until the snapshot that saw it GLACIER,
// within the class-change bound.
func TestPlanReconcile_AReattributeSettlesTheMixedProjectsHold(t *testing.T) {
	copied := daysBefore(30)
	entries, listings := dHold(copied)
	_, held := planOf(t, ReconcileRequest{Project: "p", Adopt: true, Listings: listings}, entries...)
	s := skipOf(held, "pm")
	require.NotNil(t, s)
	require.Equal(t, ReconcileMixedProjects, s.Code)
	assert.Contains(t, s.Reason, `budget entry reattribute "p" --to PROJECT --upload "up-a" --location "s3://m/x" --class "STANDARD" --at TIME --note TEXT`,
		"the hold names the way out")
	assert.NotContains(t, s.Reason, "no command closes an accrual entry")

	at := copied
	req := HandRequest{Op: HandReattribute, Project: "p", To: "q", UploadID: "up-a", Location: movedTo, Class: "STANDARD", At: at, Note: "pm's share is q's"}
	moved, hand, changed, err := planHand(AccrualLedger{Entries: entries}, req, reconcileAt, handAll)
	require.NoError(t, err)
	require.True(t, changed)

	first := reconcileAt.Add(time.Hour)
	once, rep, err := planReconcile(moved, ReconcileRequest{Project: "q", Adopt: true, At: first, Listings: listings, MinAge: DefaultReconcileMinAge}, testOpen, nil)
	require.NoError(t, err)
	require.Equal(t, []ReconcileCode{ReconcileGone, ReconcileClassClosed, ReconcileClassOpened}, codesOf(rep))
	assert.Equal(t, "q1", rep.Changes[0].EntryID)
	assert.Equal(t, hand.ContinuationID, rep.Changes[1].EntryID)
	assert.Equal(t, config.StorageClassGlacier, rep.Changes[2].Class)
	assert.Equal(t, "q", rep.Changes[2].Project)
	assert.Equal(t, 2*gib, rep.Changes[2].ToBytes, "both GiB, q's by the re-attribute")
	assert.Empty(t, rep.Skipped)
	assert.Empty(t, rep.Untracked)

	twice, rep, err := planReconcile(once, ReconcileRequest{Project: "q", Adopt: true, At: first.Add(time.Hour), Listings: listings, MinAge: DefaultReconcileMinAge}, testOpen, nil)
	require.NoError(t, err)
	assert.Empty(t, rep.Changes, "the hold is gone: nothing more is booked")
	assert.Empty(t, rep.Skipped)
	assert.Empty(t, rep.Untracked)
	assert.Equal(t, once, twice)
	_, rep = planOf(t, ReconcileRequest{Project: "p", Adopt: true, At: first.Add(2 * time.Hour), Listings: listings, MinAge: DefaultReconcileMinAge}, twice.Entries...)
	assert.Empty(t, rep.Changes, "nor in p")
	assert.Empty(t, rep.Untracked)

	for _, tc := range []struct {
		name string
		t    time.Time
	}{
		{"before the re-attribute", at.Add(-time.Hour)},
		{"after it", at.Add(time.Hour)},
		{"after the first q run", first.Add(time.Minute)},
	} {
		assert.Equal(t, 2*gib, storedAt(twice, tc.t), "%s: 2 GiB, counted once", tc.name)
	}
	assert.Zero(t, twice.ProjectCost("p", at, first.AddDate(1, 0, 0)).Total().NetCost, "p counts nothing from TIME, and books no early deletion")
}
