package cmd

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestEndBudgetHold_AnUploadARecordDoesntWhollyCountGivesOneWarning is
// #3044 review, round 4, 4: a completed upload whose record didn't count
// all its run's reservation held, as one whose gate took in a reservation
// of the upload that a run still held, was warned of twice: that a record
// counts it, and `budget release` removes the reservation; and then, as the
// reservation was left, that no record counts it, and that a resume, which
// has nothing to resume, records it. Its end says the first only now
// (round 7: that it stays counted, with no way on, StaysCountedText).
func TestEndBudgetHold_AnUploadARecordDoesntWhollyCountGivesOneWarning(t *testing.T) {
	const location = "s3://bucket/data"
	for _, tc := range []struct {
		name   string
		settle func(w io.Writer, hold *cost.BudgetHold, rec cost.UploadRecord)
	}{
		{"its run's record", func(_ io.Writer, hold *cost.BudgetHold, rec cost.UploadRecord) { recordedBudgetHold(hold, rec) }},
		{"a record its run found", func(w io.Writer, hold *cost.BudgetHold, rec cost.UploadRecord) {
			completedBudgetHold(w, hold, rec, false, location)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			store := filepath.Join(t.TempDir(), "budgets.json")
			usd := 1.0
			_, err := gateManager(t, store).UpdateGlobalBudget(cost.BudgetLimitsUpdate{MaxBudget: &usd, Window: fixedWindow(-3, 30)})
			require.NoError(t, err)
			load := budgetLoad{sizeGB: gibFor(0.90), objects: 1, uploadID: "upload-1"}
			ctx := context.Background()
			mgr := gateManager(t, store)
			first, err := enforceBudgetCaps(ctx, io.Discard, mgr, "a", "STANDARD", "us-east-1", load)
			require.NoError(t, err)
			ranBudgetHold(io.Discard, first, storedRun, "")
			// The process gates the upload again as the first run holds it:
			// the gate takes the first's reservation in, live.
			hold, err := enforceBudgetCaps(ctx, io.Discard, mgr, "a", "STANDARD", "us-east-1", load)
			require.NoError(t, err)
			ranBudgetHold(io.Discard, hold, storedRun, "")
			usage := []cost.ClassUsage{{StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 1 << 20, StoredBytes: 1 << 20,
				Objects: 1, Location: location}}
			require.NoError(t, mgr.RecordCompletedUploadByClass(ctx, "upload-1", usage, "us-east-1", "upload-1", "a", nil))

			var warn strings.Builder
			tc.settle(&warn, hold, mgr.UploadRecord("a", "upload-1", location))
			endBudgetHold(&warn, hold)
			out := warn.String()
			assert.Contains(t, out, "a run of it may have stored data after the record that counts it", out)
			assert.Equal(t, 1, strings.Count(out, "⚠️"), "one warning: %s", out)
			assert.NotContains(t, out, "budget release", "round 7: no way on but to see it: %s", out)
			assert.NotContains(t, out, "cargoship resume", "a completed upload has nothing to resume: %s", out)
			assert.NotContains(t, out, "no record counts it", out)
			assert.Equal(t, []string{"upload-1"}, heldUploads(t, store))
			endBudgetHold(io.Discard, first)
		})
	}
}
