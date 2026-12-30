//go:build integration

package cmd

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_AFoundCompletedUploadIsBookedAsItsReservationCounted pins
// #3011's review, round 3. `cargoship resume` of an upload that another run
// completed, and nothing recorded, records it (recordFoundCompleted, #1934).
// Its gate took over the reservation the interrupted run left, which
// counted the upload from that run's gate. The record books the upload from
// no later, so the window's total doesn't drop as the record releases the
// reservation. Before, it booked it from its state's start, a pipeline's,
// later than the gate, and with no start saved, from the record: the
// storage from the interrupted run to the resume was in no window.
func TestResume_AFoundCompletedUploadIsBookedAsItsReservationCounted(t *testing.T) {
	for i, after := range []time.Duration{0, 24 * time.Hour} {
		name := "no start saved"
		if after > 0 {
			name = "the state's start a day after the interrupted run's gate"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			e := newUploadEmulator(t)
			useBudgetStore(t)
			_, id := completedWithLeftState(t, e, fmt.Sprintf("found-completed-3011-%d", i))
			runBudgetCmd(t, "set", "--global", "--cost", "1000")
			require.Empty(t, ledgerEntriesOf(t, id), "nothing recorded it, or the case tests nothing")

			// The interrupted run's gate, three days back on the store's
			// clock, let it through; the run stored data, and left its
			// reservation, which no record counts.
			state, err := resume.LoadState(id)
			require.NoError(t, err)
			first := time.Now().UTC().Add(-72 * time.Hour).Truncate(time.Second)
			m := gateManager(t, storeOf(t))
			m.SetAccrualClock(func() time.Time { return first })
			project := ""
			if state.Settings != nil {
				project = state.Settings.ProjectID
			}
			// Its gate recorded where the upload is stored, as a run's
			// does: the resume replaces only a reservation at its own
			// location (#3018).
			location := cost.UploadLocation(state.Bucket, state.Prefix)
			interrupted, err := enforceBudgetCaps(ctx, io.Discard, m, project, cargoconfig.StorageClass(state.StorageClass), state.Region,
				budgetLoad{sizeGB: float64(state.TotalBytes) / (1 << 30), objects: state.TotalFiles, uploadID: id, location: location})
			require.NoError(t, err)
			require.NotNil(t, interrupted)
			ranBudgetHold(io.Discard, interrupted, storedRun, location)
			endBudgetHold(io.Discard, interrupted)
			require.Equal(t, []string{id}, heldUploads(t, storeOf(t)), "the interrupted run left its reservation, or the case tests nothing")

			state.StartTime = time.Time{}
			if after > 0 {
				state.StartTime = first.Add(after)
			}
			require.NoError(t, resume.SaveState(state))

			out, err := runResumeCmd(t, id)
			t.Log(out)
			require.NoError(t, err, out)
			require.Contains(t, out, "Upload "+id+" already completed")
			entries := ledgerEntriesOf(t, id)
			require.Len(t, entries, 1, "the resume recorded it")
			assert.False(t, entries[0].Start.After(first), "booked from no later than the interrupted run's gate counted it (%s), not from %s",
				first.Format(time.RFC3339), entries[0].Start.UTC().Format(time.RFC3339))
			assert.Empty(t, heldUploads(t, storeOf(t)), "its record released the reservation")
		})
	}
}
