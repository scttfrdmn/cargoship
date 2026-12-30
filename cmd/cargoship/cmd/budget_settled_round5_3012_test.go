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

// TestEndBudgetHold_AnUploadARecordDoesntWhollyCountSaysToCountItFirst is
// #3044 review, round 5, 2: a completed upload whose record didn't count
// all its run's reservation held was warned of with `budget release` alone,
// which removes the reservation and leaves what a run stored after the
// record counted nowhere. Its end gives the reconcile that counts it now,
// its dry run first, then its --apply, and the release last; no resume, as
// the upload is complete.
func TestEndBudgetHold_AnUploadARecordDoesntWhollyCountSaysToCountItFirst(t *testing.T) {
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
			dry := strings.Index(out, "`cargoship budget reconcile a --location "+location+" --adopt`")
			apply := strings.Index(out, "`cargoship budget reconcile a --location "+location+" --adopt --apply`")
			release := strings.Index(out, "`"+cost.ReleaseCommand(hold.ID())+"`")
			require.NotEqual(t, -1, dry, "the reconcile's dry run: %s", out)
			require.NotEqual(t, -1, apply, "the reconcile: %s", out)
			require.NotEqual(t, -1, release, "the release: %s", out)
			assert.Less(t, dry, apply, "the dry run first: %s", out)
			assert.Less(t, apply, release, "the release last: %s", out)
			assert.Equal(t, 1, strings.Count(out, "budget release"), out)
			assert.NotContains(t, out, "cargoship resume", "a completed upload has nothing to resume: %s", out)
			assert.NotContains(t, out, "s3://BUCKET/PREFIX", "the record's location, not a placeholder: %s", out)
			endBudgetHold(io.Discard, first)
		})
	}
}
