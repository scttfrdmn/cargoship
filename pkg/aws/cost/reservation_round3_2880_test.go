package cost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #2880 review, round 3: a completed run whose cost record failed left a
// reservation whose way on was a resume, which had nothing to do; a series
// gate replaced a failed cycle's reservation, which dropped the count of
// what that cycle stored, still in S3 as its own upload; a hold's storing
// mark was written only with its next renewal or its End, so a run that
// stored data and whose End then failed left a reservation the next gate
// of its Manager took for one that stored nothing, and replaced.

// flakyReservations is a local store whose reservation writes fail while
// fail is set.
type flakyReservations struct {
	localStore
	fail *atomic.Bool
}

func (s flakyReservations) reservationStore() reservationStore {
	return flakyWrites{reservationStore: s.localStore.reservationStore(), fail: s.fail}
}

type flakyWrites struct {
	reservationStore
	fail *atomic.Bool
}

func (w flakyWrites) saveReservations(ctx context.Context, d reservationDoc, tok Token) error {
	if w.fail.Load() {
		return errors.New("injected reservations write failure")
	}
	return w.reservationStore.saveReservations(ctx, d, tok)
}

// failingSaves is a local store whose first fails ledger saves fail.
type failingSaves struct {
	localStore
	fails *atomic.Int32
}

func (s failingSaves) Save(state LedgerState, tok Token) error {
	if s.fails.Add(-1) >= 0 {
		return errors.New("injected save failure")
	}
	return s.localStore.Save(state, tok)
}

func TestReserveUploads_ASeriesKeepsItsFailedCyclesCounted(t *testing.T) {
	store := reservedLifetimeBudget(t, 15)
	clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
	ms := clockedManagers(t, store, clock, 2)
	cycle := HoldRequest{Series: "ghostship:writer-1", Loads: [][]NewUpload{bigLoad}}
	var made time.Time
	for i := range 2 { // a writer's cycles, each failing once it stored data
		holds, err := ms[0].ReserveUploads("p", cycle)
		require.NoError(t, err, "cycle %d", i)
		storing(t, holds[0], fmt.Sprintf("cycle-%d", i))
		left, err := holds[0].End()
		require.NoError(t, err)
		require.True(t, left)
		require.Len(t, storedReservations(t, store), i+1, "cycle %d: what each failed cycle stored is still in S3, counted", i)
		if i == 0 {
			made = storedReservations(t, store)[0].Expires
		}
		clock.add(72 * time.Hour)
	}
	rs := storedReservations(t, store)
	first := rs[0]
	if first.UploadID != "cycle-0" {
		first = rs[1]
	}
	assert.True(t, first.Expires.After(made), "the next cycle's gate extended it: the writer can't delete what it stored")

	_, err := ms[1].ReserveUploads("p", cycle)
	var over *BudgetExceededError
	require.ErrorAs(t, err, &over, "the failed cycles' data and the next cycle's are over the budget")
	for _, id := range []string{"cycle-0", "cycle-1"} {
		assert.Contains(t, err.Error(), "upload "+id+", a ghostship cycle that failed, was left at")
	}
	assert.Contains(t, err.Error(), "what it stored is still in S3, an upload of its own that no record counts and the writer can't delete")
	assert.NotContains(t, err.Error(), "resuming it (", "a later cycle doesn't replace it")
	assert.Contains(t, err.Error(), "`unfinished_uploads`", "its writer's heartbeat names it, once it can only be deleted (#2988)")
}

func TestReserveUploads_ASeriesExtendsAFailedCyclesReservationAsItWasRead(t *testing.T) {
	store := reservedLifetimeBudget(t, 15)
	m := testManager(t, store, &bytes.Buffer{})
	cycle := HoldRequest{Series: "ghostship:writer-1", Loads: [][]NewUpload{smallLoad}}
	h, err := m.ReserveUploads("p", cycle)
	require.NoError(t, err)
	storing(t, h[0], "cycle-0")
	_, err = h[0].End()
	require.NoError(t, err)
	editReservations(t, store, func(e map[string]any) { e["priority"] = "fleet" }) // a later release's field
	before := storedReservations(t, store)[0].Expires

	time.Sleep(10 * time.Millisecond)
	next, err := m.ReserveUploads("p", cycle)
	require.NoError(t, err)
	t.Cleanup(func() { _ = next[0].Release() })
	assert.Contains(t, reservationFile(t, store), `"priority": "fleet"`, "extended, the entry keeps what it was read with")
	for _, r := range storedReservations(t, store) {
		if r.UploadID == "cycle-0" {
			assert.True(t, r.Expires.After(before), "and expires later")
		}
	}
}

func TestReserveUploads_ACompletedCycleWhoseRecordFailedIsNeverReplaced(t *testing.T) {
	store := reservedLifetimeBudget(t, 15)
	m := testManager(t, store, &bytes.Buffer{})
	cycle := HoldRequest{Series: "ghostship:writer-1", Loads: [][]NewUpload{bigLoad}}
	h, err := m.ReserveUploads("p", cycle)
	require.NoError(t, err)
	require.NoError(t, h[0].Name("cycle-0"))
	require.NoError(t, h[0].Stored(), "the cycle stored its upload") // #2880 review, round 7: as ranBudgetHold marks it
	require.NoError(t, h[0].Unrecorded("s3://b/writers/w1"))
	left, err := h[0].End()
	require.NoError(t, err)
	require.True(t, left)

	next, err := m.ReserveUploads("p", cycle)
	require.NoError(t, err)
	t.Cleanup(func() { _ = next[0].Release() })
	rs := storedReservations(t, store)
	require.Len(t, rs, 2, "its upload is in S3, complete, and no record counts it")
	for _, r := range rs {
		if r.UploadID == "cycle-0" {
			assert.False(t, r.Completed.IsZero())
			assert.Equal(t, "s3://b/writers/w1", r.Location)
		}
	}

	_, err = testManager(t, store, &bytes.Buffer{}).ReserveUploads("p", HoldRequest{Loads: [][]NewUpload{bigLoad}})
	var over *BudgetExceededError
	require.ErrorAs(t, err, &over)
	assert.Contains(t, err.Error(), "upload cycle-0 was completed at")
	assert.Contains(t, err.Error(), "but its cost record failed")
	assert.Contains(t, err.Error(), "`cargoship budget reconcile p --location s3://b/writers/w1 --adopt --apply` records it, "+
		"and then `cargoship budget release cycle-0` removes the reservation")
	assert.NotContains(t, err.Error(), "cargoship resume cycle-0")
}

func TestBudgetHold_StoredIsWrittenAtOnce(t *testing.T) {
	var fail atomic.Bool
	base := reservedLifetimeBudget(t, 15)
	store := flakyReservations{localStore: base, fail: &fail}
	m := testManager(t, store, &bytes.Buffer{})
	h, err := m.ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	require.NoError(t, h.Name("up-1"))
	require.NoError(t, h.Stored())
	rs := storedReservations(t, base)
	require.Len(t, rs, 1)
	assert.False(t, rs[0].Stored.IsZero(), "the store says it stored data before its End")
	assert.True(t, rs[0].Left.IsZero())
	h.abandon()         // its run died, or its End failed: the store holds it as written
	m.storing.ids = nil // only the store's word, then
	next, err := m.ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	t.Cleanup(func() { _ = next.Release() })
	assert.Len(t, storedReservations(t, base), 2, "its Manager's next gate counts it: the store says it stored data")

	// The mark's write fails, and so does the End's: the store says the
	// run stored nothing, and this process knows it did.
	h2, err := m.ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	require.NoError(t, h2.Name("up-2"))
	fail.Store(true)
	assert.ErrorContains(t, h2.Stored(), "this process counts it so")
	left, err := h2.End()
	assert.True(t, left, "it is storing all the same")
	require.Error(t, err)
	fail.Store(false)
	for _, r := range storedReservations(t, base) {
		if r.UploadID == "up-2" {
			require.True(t, r.Stored.IsZero() && r.Left.IsZero(), "the store missed both writes")
		}
	}
	third, err := m.ReserveWindowBudgets("p", "", smallLoad)
	require.NoError(t, err)
	t.Cleanup(func() { _ = third.Release() })
	var ids []string
	for _, r := range storedReservations(t, base) {
		ids = append(ids, r.UploadID)
	}
	assert.Contains(t, ids, "up-2", "its Manager's next gate doesn't replace one it knows stored data")
}

func TestRecordCompletedUploadPriced_TriesAFailedSaveOnceMore(t *testing.T) {
	ctx := context.Background()
	record := func(t *testing.T, fails int32) (float64, error) {
		t.Helper()
		base, _ := localTestStore(t)
		var n atomic.Int32
		n.Store(fails)
		m, err := newManagerWithStore(testCostConfig(), aws.Config{}, nil, failingSaves{localStore: base, fails: &n})
		require.NoError(t, err)
		m.saveWait = noWait
		err = m.RecordCompletedUploadPriced(ctx, ctx, "up-1", []ClassUsage{{StorageClass: config.StorageClassStandard,
			SizeBytes: 10 * gib, Objects: 1, Location: "s3://b/p"}}, "us-east-1", "up-1", "p", nil)
		fresh := testManager(t, base, nil)
		return fresh.GetReporter().GetProjectCosts("p"), err
	}
	once, err := record(t, 0)
	require.NoError(t, err)
	require.Positive(t, once)

	retried, err := record(t, 1)
	require.NoError(t, err, "the save is tried once more")
	assert.InDelta(t, once, retried, 1e-9, "and the upload is recorded once")

	_, err = record(t, 2)
	assert.ErrorContains(t, err, "the upload's cost was not saved to the budget store")
}

func TestGateReservation_SaysHowEachLeftOneEnds(t *testing.T) {
	at := time.Date(2026, 12, 27, 14, 2, 0, 0, time.UTC)
	base := GateReservation{UploadID: "up-1", ID: "r1", Project: "p", Host: "host-a", Made: at, Left: at, Expires: at.Add(LeftReservationTTL)}
	for name, tc := range map[string]struct {
		edit func(*GateReservation)
		says []string
		not  string
	}{
		"completed, its record failed": {
			edit: func(r *GateReservation) { r.Completed, r.Location = at, "s3://b/p" },
			says: []string{"`cargoship budget reconcile p --location s3://b/p --adopt --apply` records it",
				"`cargoship budget release up-1` removes the reservation"},
			not: "cargoship resume",
		},
		"a migration with no source to resume from": {
			edit: func(r *GateReservation) { r.NoResume, r.Location = true, "s3://b/p" },
			says: []string{"its source is gone, so it can't be resumed",
				"delete what it lists (`cargoship delete s3://b/p/uploads/up-1`). If the dry run says `⛔ This delete would be " +
					"REFUSED`, don't delete", releasedOnceNothingIsStored},
			not: "cargoship resume",
		},
		"a refused run (#2880 review, round 4)": {
			edit: func(r *GateReservation) { r.NoResume, r.Refused, r.Location = true, true, "s3://b/p" },
			says: []string{"a check refused its version, so no resume may complete it",
				"delete what it lists (`cargoship delete s3://b/p/uploads/up-1`). If the dry run says `⛔ This delete would be " +
					"REFUSED`, don't delete", releasedOnceNothingIsStored},
			not: "cargoship resume",
		},
		"a fresh run whose cleanup removed its resume state (#2880 review, round 6)": {
			edit: func(r *GateReservation) { r.NoResume, r.StateRemoved, r.Location = true, true, "s3://b/p" },
			says: []string{"its cleanup removed its resume state, so no resume can finish it",
				"Then `cargoship delete s3://b/p/uploads/up-1 --dry-run` reads it as the delete would",
				releasedOnceNothingIsStored},
			not: "cargoship resume",
		},
		"a failed cycle": {
			edit: func(r *GateReservation) { r.Series = true },
			says: []string{"a ghostship cycle that failed", "the writer's later cycles keep it counted",
				"`cargoship resume up-1` there, with the agent stopped"}, // #2988
			not: "resuming it (",
		},
		"a resumable run": {
			edit: func(*GateReservation) {},
			// #2988: a dry run of it, for a completed upload's data, is a check
			// before a delete. #3067: its --apply comes after what to check in
			// that dry run (AdoptText), and never on its own.
			says: []string{"resuming it (`cargoship resume up-1` there) records it",
				"is a dry run of its record, which writes nothing: check that it reports upload up-1 `adopted`, and nothing " +
					"you don't expect, as --adopt opens an entry for every upload under the location that no open entry stands " +
					"for; then `cargoship budget reconcile p --location s3://BUCKET/PREFIX --adopt --apply` records it"},
			not: "--adopt`, a dry run, and then with --apply",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := base
			tc.edit(&r)
			text := leftReservationText(r)
			for _, s := range tc.says {
				assert.Contains(t, text, s)
			}
			assert.NotContains(t, text, tc.not)
		})
	}
	// #3067: ReconcileCommand is gone, as nothing but tests used it once
	// #3013 gave every record its dry run first (AdoptText); the quoting
	// it pinned is reconcileCommand's, which AdoptText's commands use.
	assert.Equal(t, "cargoship budget reconcile PROJECT --adopt --apply", reconcileCommand("", "", " --adopt --apply"))
	assert.Equal(t, "cargoship budget reconcile --location s3://b/p --adopt --apply -- -p",
		reconcileCommand("-p", "s3://b/p", " --adopt --apply"))
	assert.Equal(t, "cargoship delete s3://b/uploads/up-1", DeleteUploadCommand("s3://b/", "up-1"))
}

// TestBudgetHold_UnrecordedIsWrittenAtOnce: the completed mark is in the
// store before the hold ends, so a gate that counts it gives reconcile as
// the way on.
func TestBudgetHold_UnrecordedIsWrittenAtOnce(t *testing.T) {
	store := reservedLifetimeBudget(t, 15)
	m := testManager(t, store, &bytes.Buffer{})
	h, err := m.ReserveWindowBudgets("p", "up-1", smallLoad)
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Release() })
	require.NoError(t, h.Stored(), "the run stored its upload") // #2880 review, round 7: as ranBudgetHold marks it
	require.NoError(t, h.Unrecorded("s3://b/p"))
	rs := storedReservations(t, store)
	require.Len(t, rs, 1)
	assert.False(t, rs[0].Completed.IsZero())
	assert.False(t, rs[0].Stored.IsZero())
	data, err := json.Marshal(gateReservationOf(rs[0]))
	require.NoError(t, err)
	assert.Contains(t, string(data), `"location":"s3://b/p"`)
}
