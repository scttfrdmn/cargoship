package cmd

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestBudgetHold_ACompletedUploadsReservationItsRecordDoesntSettleStaysCounted
// is #3044 review, round 7: a completed upload's hold its own record
// doesn't settle, as it took in a reservation of the upload that a run
// still held (Uncounted), or as no record its run could read counts the
// upload in its project (RecordedApart), had its end give a reconcile, an
// adopt or a release, each with a path that errs low, and `budget status`
// then listed its reservation with the default ways on, a resume and a
// release among them. Its end, its status line and --json say only that it
// stays counted, erring high, why, until when, and where to see it: `budget
// status` of its project.
func TestBudgetHold_ACompletedUploadsReservationItsRecordDoesntSettleStaysCounted(t *testing.T) {
	const location = "s3://bucket/data"
	for _, tc := range []struct {
		name    string
		project string // the record's, "" for none
		settle  func(w io.Writer, hold *cost.BudgetHold, rec cost.UploadRecord)
		why     string
	}{
		{"its run's record", "a", func(_ io.Writer, hold *cost.BudgetHold, rec cost.UploadRecord) {
			recordedBudgetHold(hold, rec)
		}, cost.StoredAfterRecord},
		{"a record its run found", "a", func(w io.Writer, hold *cost.BudgetHold, rec cost.UploadRecord) {
			completedBudgetHold(w, hold, rec, false, location)
		}, cost.StoredAfterRecord},
		{"its run's record, under another project", "q", func(_ io.Writer, hold *cost.BudgetHold, rec cost.UploadRecord) {
			recordedBudgetHold(hold, rec)
		}, cost.NoRecordInProject},
		{"a record its run found, under another project", "q", func(w io.Writer, hold *cost.BudgetHold, rec cost.UploadRecord) {
			completedBudgetHold(w, hold, rec, false, location)
		}, cost.NoRecordInProject},
		{"its run's record, none it could read", "", func(_ io.Writer, hold *cost.BudgetHold, rec cost.UploadRecord) {
			recordedBudgetHold(hold, rec)
		}, cost.NoRecordInProject},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			store := filepath.Join(t.TempDir(), "budgets.json")
			usd := 1.0
			_, err := gateManager(t, store).UpdateGlobalBudget(cost.BudgetLimitsUpdate{MaxBudget: &usd, Window: fixedWindow(-3, 30)})
			require.NoError(t, err)
			// `budget status a` needs a budget of a's own.
			ample := 100.0
			_, err = gateManager(t, store).UpdateProjectBudget("a", cost.BudgetLimitsUpdate{MaxBudget: &ample, Window: fixedWindow(-3, 30)})
			require.NoError(t, err)
			load := budgetLoad{sizeGB: gibFor(0.90), objects: 1, uploadID: "upload-1"}
			ctx := context.Background()
			mgr := gateManager(t, store)
			first, err := enforceBudgetCaps(ctx, io.Discard, mgr, "a", "STANDARD", "us-east-1", load)
			require.NoError(t, err)
			defer func() { require.NoError(t, first.Release()) }()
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
			assertStaysCounted3012(t, "its end", warn.String())
			assert.Equal(t, 1, strings.Count(warn.String(), "⚠️"), "one warning: %s", warn.String())

			for _, scope := range []string{"a", "--global"} {
				stdout, stderr, err := runSplit(t, "budget", "status", scope, "--store", store)
				require.NoError(t, err, stderr)
				var line string
				for l := range strings.Lines(stdout) {
					if strings.Contains(l, "upload upload-1") && !strings.Contains(l, "in flight") {
						require.Empty(t, line, "one line of its reservation:\n%s", stdout)
						line = l
					}
				}
				assertStaysCounted3012(t, "its status line, "+scope, line)
				assert.NotContains(t, stdout, "cargoship resume", stdout)
			}

			stdout, stderr, err := runSplit(t, "budget", "status", "a", "--store", store, "--json")
			require.NoError(t, err, stderr)
			var status struct {
				Reservations []cost.GateReservation `json:"reservations"`
			}
			require.NoError(t, json.Unmarshal([]byte(stdout), &status))
			var marked []string
			for _, r := range status.Reservations {
				if r.ID == hold.ID() {
					marked = append(marked, r.StaysCounted)
				}
			}
			assert.Equal(t, []string{tc.why}, marked, stdout)
		})
	}
}

// assertStaysCounted3012 asserts that text, what what says of a completed
// upload's reservation that stays counted, says so, with `budget status a`,
// its project's, to see it, and gives no way on that removes or recounts
// it, nor a resume.
func assertStaysCounted3012(t *testing.T, what, text string) {
	t.Helper()
	assert.Contains(t, text, "upload upload-1 is complete", "%s: %s", what, text)
	assert.Contains(t, text, "stays counted, erring high", "%s: %s", what, text)
	assert.Contains(t, text, "`cargoship budget status a`", "%s: %s", what, text)
	for _, way := range []string{"budget release", "reconcile", "adopt", "cargoship resume", "cargoship delete"} {
		assert.NotContains(t, text, way, "%s: %s", what, text)
	}
}
