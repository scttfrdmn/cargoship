package cmd

import (
	"context"
	"io"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestCompletedBudgetHold_ARecordCountsOnlyItsProjectAndLocation is #3044
// review, round 3, 3: a resume that found its upload completed asked
// whether the ledger records the upload by its id alone, so a record of
// the same id under another project, or at another location, settled its
// hold, and released what it took in from a run of its own project's
// upload. Only a record in its project at its location counts it now; one
// elsewhere leaves the hold, which holds what the earlier run stored, as a
// completed upload's that no record counts.
func TestCompletedBudgetHold_ARecordCountsOnlyItsProjectAndLocation(t *testing.T) {
	const location = "s3://bucket/data"
	for _, tc := range []struct {
		name, project, at string
		counted           bool
	}{
		{"another project's record", "q", location, false},
		{"a record at another location", "a", "s3://bucket/other", false},
		{"its own project's, at its location", "a", location, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			store := filepath.Join(t.TempDir(), "budgets.json")
			usd := 1.0
			_, err := gateManager(t, store).UpdateGlobalBudget(cost.BudgetLimitsUpdate{MaxBudget: &usd, Window: fixedWindow(-3, 30)})
			require.NoError(t, err)
			load := budgetLoad{sizeGB: gibFor(0.90), objects: 1}
			ctx := context.Background()
			// A day and more before the record, by this host's clock, which
			// dates it on a local store.
			var at atomic.Int64
			at.Store(time.Now().Add(-26 * time.Hour).UnixNano())
			clocked := func() *cost.Manager {
				m := gateManager(t, store)
				m.SetAccrualClock(func() time.Time { return time.Unix(0, at.Load()).UTC() })
				return m
			}

			run, err := enforceBudgetCaps(ctx, io.Discard, clocked(), "a", "STANDARD", "us-east-1", load)
			require.NoError(t, err)
			nameBudgetHold(io.Discard, run, "upload-1")
			ranBudgetHold(io.Discard, run, storedRun, "")
			endBudgetHold(io.Discard, run) // it stopped with data stored
			at.Add(int64(time.Minute))
			resumed := load
			resumed.uploadID = "upload-1"
			mgr := clocked()
			hold, err := enforceBudgetCaps(ctx, io.Discard, mgr, "a", "STANDARD", "us-east-1", resumed)
			require.NoError(t, err, "the resume takes in the reservation its run left")
			require.Equal(t, []string{"upload-1"}, heldUploads(t, store))

			at.Add(int64(26 * time.Hour))
			usage := []cost.ClassUsage{{StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 1 << 20, StoredBytes: 1 << 20,
				Objects: 1, Location: tc.at}}
			require.NoError(t, clocked().RecordCompletedUploadByClass(ctx, "upload-1", usage, "us-east-1", "upload-1", tc.project, nil))

			// The resume finds the upload completed.
			rec := ledgerRecord(io.Discard, mgr, hold.Project(), "upload-1", location)
			assert.Equal(t, tc.counted, rec.Found())
			completedBudgetHold(io.Discard, hold, rec, false, location)
			endBudgetHold(io.Discard, hold)
			if tc.counted {
				assert.Empty(t, heldUploads(t, store), "the record counts what the resume took in")
				return
			}
			assert.Equal(t, []string{"upload-1"}, heldUploads(t, store), "no record of project a's upload at its location counts it")
		})
	}
}
