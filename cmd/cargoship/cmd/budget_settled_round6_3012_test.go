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

// TestEndBudgetHold_ACompletedUploadsRecordThatSettlesNoneOfItNamesNoResume
// is #3044 review, round 6, 1: a hold whose upload's record was under
// another project than its gate's, as recordFoundCompleted records under
// the state's, or none it could read, was neither settled nor marked
// uncounted, and its end said to resume the upload, which is complete and
// recorded. Its end says it is complete, and gives the reconcile of the
// record's project, or, with no record of the upload in its own, the adopt
// that records it there, its dry run first, and the release last.
func TestEndBudgetHold_ACompletedUploadsRecordThatSettlesNoneOfItNamesNoResume(t *testing.T) {
	const location = "s3://bucket/data"
	for _, tc := range []struct {
		name    string
		project string // the record's, "" for none
		settle  func(w io.Writer, hold *cost.BudgetHold, rec cost.UploadRecord)
		steps   []string
	}{
		{"its run's record, under the state's project", "q", func(_ io.Writer, hold *cost.BudgetHold, rec cost.UploadRecord) {
			recordedBudgetHold(hold, rec)
		}, []string{"under project q", "`cargoship budget reconcile q --location " + location + " --adopt`",
			"`cargoship budget reconcile q --location " + location + " --adopt --apply`"}},
		{"a record its run found, under the state's project", "q", func(w io.Writer, hold *cost.BudgetHold, rec cost.UploadRecord) {
			completedBudgetHold(w, hold, rec, false, location)
		}, []string{"under project q", "`cargoship budget reconcile q --location " + location + " --adopt`",
			"`cargoship budget reconcile q --location " + location + " --adopt --apply`"}},
		{"its run's record, none it could read", "", func(_ io.Writer, hold *cost.BudgetHold, rec cost.UploadRecord) {
			recordedBudgetHold(hold, rec)
		}, []string{"no record of it in this run's project a", "`cargoship budget reconcile a --location s3://BUCKET/PREFIX --adopt`",
			"`adopted`", "`cargoship budget reconcile a --location s3://BUCKET/PREFIX --adopt --apply`"}},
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
			var rec cost.UploadRecord
			if tc.project != "" {
				usage := []cost.ClassUsage{{StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 1 << 20, StoredBytes: 1 << 20,
					Objects: 1, Location: location}}
				require.NoError(t, mgr.RecordCompletedUploadByClass(ctx, "upload-1", usage, "us-east-1", "upload-1", tc.project, nil))
				rec = mgr.UploadRecord(tc.project, "upload-1", location)
				require.True(t, rec.Found())
			}

			var warn strings.Builder
			tc.settle(&warn, hold, rec)
			endBudgetHold(&warn, hold)
			out := warn.String()
			t.Log(out)
			assert.NotContains(t, out, "cargoship resume", "a completed upload has nothing to resume: %s", out)
			assert.NotContains(t, out, "Resuming", out)
			assert.Contains(t, out, "upload upload-1 is complete", out)
			assertInOrder3012(t, out, append(tc.steps, "`"+cost.ReleaseCommand(hold.ID())+"`")...)
			assert.Equal(t, 1, strings.Count(out, "budget release"), out)
			endBudgetHold(io.Discard, first)
		})
	}
}

// assertInOrder3012 asserts that each of parts is in text, after the one
// before it.
func assertInOrder3012(t *testing.T, text string, parts ...string) {
	t.Helper()
	at := 0
	for _, p := range parts {
		i := strings.Index(text[at:], p)
		if !assert.GreaterOrEqual(t, i, 0, "%q after %q in\n%s", p, text[:at], text) {
			return
		}
		at += i + len(p)
	}
}
