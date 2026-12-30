package cmd

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestRecordCompletedCost_BooksTheRunsStorageBeforeItsRecord is #3011's
// repro at the record the commands make: a 10 TiB STANDARD upload gated
// under a lifetime cost budget, its reservation marked stored, and recorded
// six days later (the issue's ten, less than LeftReservationTTL, which
// keeps the reservation counted though the test's clock runs no renewal).
// Before the record the gate counts the reservation from when it let the
// run through; the record's entry accrued from the record's time, so once
// the record released the reservation, the days of storage between them
// were booked nowhere, and the window's total dropped by them: $45.58 here
// at the fallback table's rate, $75.97 for the issue's ten days. The entry
// now accrues from when the gate let the run through, so the total neither
// drops nor rises at the release.
func TestRecordCompletedCost_BooksTheRunsStorageBeforeItsRecord(t *testing.T) {
	ctx := context.Background()
	store := filepath.Join(t.TempDir(), "budgets.json")
	var at atomic.Int64 // the managers' clock, as one host's
	now := time.Now().UTC().Truncate(time.Second)
	at.Store(now.AddDate(0, 0, -6).UnixNano()) // within LeftReservationTTL: kept for its data
	clocked := func() *cost.Manager {
		m := gateManager(t, store)
		m.SetAccrualClock(func() time.Time { return time.Unix(0, at.Load()).UTC() })
		return m
	}
	usd := 100000.0
	_, err := clocked().UpdateProjectBudget("a", cost.BudgetLimitsUpdate{MaxBudget: &usd, Window: &cost.WindowSpec{Type: cost.WindowLifetime}})
	require.NoError(t, err)

	const objects = 10240
	size := int64(10) << 40
	mgr := clocked()
	hold, err := enforceBudgetCaps(ctx, io.Discard, mgr, "a", "STANDARD", "us-east-1",
		budgetLoad{sizeGB: float64(size) / (1 << 30), objects: objects})
	require.NoError(t, err)
	require.NotNil(t, hold, "a cost budget reserves what its gate lets through")
	nameBudgetHold(io.Discard, hold, "upload-3011")
	ranBudgetHold(io.Discard, hold, storedRun, "") // it stored data from the gate on

	// The window's total at now, without a probe's own upload: what the
	// ledger holds, and what the gate's reservations count.
	tiny := 1e-6
	_, err = clocked().UpdateProjectBudget("a", cost.BudgetLimitsUpdate{MaxBudget: &tiny})
	require.NoError(t, err)
	at.Store(now.UnixNano())
	est, err := mgr.EstimateOperationCost(ctx, "upload", 1e-6, 1, "STANDARD", "us-east-1")
	require.NoError(t, err)
	probe, err := cost.NewUploadOf("STANDARD", 1024, est)
	require.NoError(t, err)
	total := func(when string) (float64, float64) {
		t.Helper()
		_, err := clocked().ReserveWindowBudgets("a", "", []cost.NewUpload{probe})
		var over *cost.BudgetExceededError
		require.ErrorAs(t, err, &over, "%s: the probe is refused, so its projection is had", when)
		p := over.Projection
		return p.WithoutUpload().Plus(p.Reserved).NetCost, p.Reserved.NetCost
	}
	held, reserved := total("held")
	require.Greater(t, reserved, 270.0, "10 TiB counted from the gate: six days and the month ahead, or the case tests nothing")

	got := recordCompletedCost(ctx, io.Discard, mgr, completedCost{projectID: "a", storageClass: "STANDARD", region: "us-east-1",
		uploadID: "upload-3011", bytes: size, stored: size, objects: objects, location: "s3://bucket/prefix", hold: hold, completed: true})
	require.Equal(t, costRecorded, got)
	endBudgetHold(io.Discard, hold) // its record counts it: released
	assert.Empty(t, heldUploads(t, store), "its record released the reservation, or the case tests nothing")

	recorded, left := total("recorded")
	assert.Zero(t, left, "no reservation is left")
	assert.InDelta(t, held, recorded, 0.01, "the window's total is the same once the record releases the reservation: "+
		"neither the six days stored before the record dropped (%.2f then %.2f), nor counted twice", held, recorded)
}

// TestRecordCompletedCost_BooksAResumesStoredPartAsItsReservationCounted
// pins #3011's review, round 2, for a resume. The interrupted run's gate let
// it through six days back, and it left its reservation holding what it
// stored. The resume's gate, two days back, replaces that reservation,
// inheriting when its data began to be stored, the interrupted run's gate,
// and counts the stored part from then. The resume's record books that part
// from the same time: from the earlier of the state's start, the first run's
// pipeline, and the reservation's inherited start, so the window's total
// doesn't drop as the record releases the reservation. Before, it booked the
// part from the state's start, a day after the first gate here, and with no
// start saved, not at all before the resume: the window dropped by the part's
// size over that day, or over the whole interruption, which erred low.
func TestRecordCompletedCost_BooksAResumesStoredPartAsItsReservationCounted(t *testing.T) {
	for name, started := range map[string]time.Duration{"the state's start a day after the first gate": 24 * time.Hour, "no start saved": 0} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := filepath.Join(t.TempDir(), "budgets.json")
			var at atomic.Int64
			now := time.Now().UTC().Truncate(time.Second)
			first := now.AddDate(0, 0, -6)
			at.Store(first.UnixNano())
			clocked := func() *cost.Manager {
				m := gateManager(t, store)
				m.SetAccrualClock(func() time.Time { return time.Unix(0, at.Load()).UTC() })
				return m
			}
			usd := 100000.0
			_, err := clocked().UpdateProjectBudget("a", cost.BudgetLimitsUpdate{MaxBudget: &usd, Window: &cost.WindowSpec{Type: cost.WindowLifetime}})
			require.NoError(t, err)

			const id, objects = "upload-3011r", 10241
			part, rest := int64(10)<<40, int64(1)<<30 // what the interrupted run stored, and what the resume stores
			whole := budgetLoad{sizeGB: float64(part+rest) / (1 << 30), objects: objects, uploadID: id}
			interrupted, err := enforceBudgetCaps(ctx, io.Discard, clocked(), "a", "STANDARD", "us-east-1", whole)
			require.NoError(t, err)
			require.NotNil(t, interrupted)
			ranBudgetHold(io.Discard, interrupted, storedRun, "")
			endBudgetHold(io.Discard, interrupted) // stopped, its data counted by no record: left
			require.Equal(t, []string{id}, heldUploads(t, store), "the interrupted run left its reservation, or the case tests nothing")

			state := &resume.UploadState{UploadID: id, CompletedBytes: part, CompletedFiles: objects - 1}
			if started > 0 {
				state.StartTime = first.Add(started)
			}
			at.Store(now.AddDate(0, 0, -2).UnixNano())
			mgr := clocked()
			hold, err := enforceBudgetCaps(ctx, io.Discard, mgr, "a", "STANDARD", "us-east-1", resumedLoad(whole, state))
			require.NoError(t, err)
			require.NotNil(t, hold)
			ranBudgetHold(io.Discard, hold, storedRun, "")

			tiny := 1e-6
			_, err = clocked().UpdateProjectBudget("a", cost.BudgetLimitsUpdate{MaxBudget: &tiny})
			require.NoError(t, err)
			at.Store(now.UnixNano())
			est, err := mgr.EstimateOperationCost(ctx, "upload", 1e-6, 1, "STANDARD", "us-east-1")
			require.NoError(t, err)
			probe, err := cost.NewUploadOf("STANDARD", 1024, est)
			require.NoError(t, err)
			total := func(when string) float64 {
				t.Helper()
				_, err := clocked().ReserveWindowBudgets("a", "", []cost.NewUpload{probe})
				var over *cost.BudgetExceededError
				require.ErrorAs(t, err, &over, "%s: the probe is refused, so its projection is had", when)
				return over.Projection.WithoutUpload().Plus(over.Projection.Reserved).NetCost
			}
			held := total("held")

			got := recordCompletedCost(ctx, io.Discard, mgr, completedCost{projectID: "a", storageClass: "STANDARD", region: "us-east-1",
				uploadID: id, bytes: part + rest, stored: part + rest, objects: objects, location: "s3://bucket/prefix",
				resumed: resumedRunOf(state, nil), hold: hold, completed: true, started: now.AddDate(0, 0, -2)})
			require.Equal(t, costRecorded, got)
			endBudgetHold(io.Discard, hold)
			require.Empty(t, heldUploads(t, store), "its record released the reservation, or the case tests nothing")
			recorded := total("recorded")
			// The resume's own GiB was counted from the first gate too, which
			// erred high by under a cent; the record books it from the
			// resume's gate.
			assert.InDelta(t, held, recorded, 0.01, "the window's total is the same once the record releases the reservation (%.2f then %.2f)",
				held, recorded)
		})
	}
}

// TestRecordFoundCompleted_BooksAnUploadWithNoStartSavedFromItsManifest
// pins #3011's review, round 3, where no gate held the upload: `upload
// --resume` and `create upload --resume` find an upload completed before
// they gate it, and a sync or a cycle records a version it builds on. With
// no start its state saved, the record books the upload from when its
// first run began, its manifest's CreatedAt, which a resume keeps
// (manifest.NewBuilderFromExisting); where the state's start is later, from
// the manifest's. Before, with no start saved it booked it from the
// record: the storage from the first run on was in no window.
func TestRecordFoundCompleted_BooksAnUploadWithNoStartSavedFromItsManifest(t *testing.T) {
	created := time.Now().UTC().Add(-72 * time.Hour).Truncate(time.Second)
	for name, start := range map[string]time.Time{"no start saved": {}, "a start after the manifest's": created.Add(24 * time.Hour)} {
		t.Run(name, func(t *testing.T) {
			reconcileStore(t)
			id := fmt.Sprintf("20261230-%016x", time.Now().UnixNano())
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: "b", Prefix: "p", CreatedAt: created,
				Files:       []manifest.FileEntry{{Path: "/src/a", Size: 1 << 30}},
				TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: "p/uploads/" + id + "/shard-0/chunk-0.tar.zst", CompressedSize: 1 << 30}}}
			require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StorageClass: "STANDARD", TotalBytes: 1 << 30,
				StartTime: start, Settings: &resume.UploadSettings{ProjectID: "p"}}))
			t.Cleanup(func() { _ = resume.DeleteState(id) })

			var warn strings.Builder
			rec, _ := recordFoundCompleted(context.Background(), &warn, nil, id, func() (*manifest.Manifest, error) { return m, nil },
				completedCost{region: "us-east-1", location: "s3://b/p"})
			require.True(t, rec.Found(), warn.String())
			entries := accrualEntryOf(t, id)
			require.Len(t, entries, 1, warn.String())
			assert.True(t, entries[0].Start.Equal(created), "from its first run's start, its manifest's %s, not %s",
				created.Format(time.RFC3339), entries[0].Start.UTC().Format(time.RFC3339))
		})
	}
}
