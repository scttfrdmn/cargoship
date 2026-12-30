//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// #3002: a reservation dated far ahead, damaged or written by hand, was
// counted until that date, and the refusal it caused named neither it nor
// a way on. It is now counted as read, and named, with its date and the
// commands that tell what its run stored and release it, by the gate's
// refusal, by `budget status`, and in its --json; and its release lets the
// gate through. Each with a local store and an s3:// one.

// datedStore3002 points the budget store at a fresh local file, or, with
// s3Store, at a fresh s3:// store in e's bucket, and returns how to edit
// the reservations it holds, each as a JSON object.
func datedStore3002(t *testing.T, e *uploadEmulator, s3Store bool) (edit func(func(map[string]any))) {
	t.Helper()
	var read func() []byte
	var write func([]byte)
	if s3Store {
		key := reservationsKey(useS3BudgetStore(t, e))
		read = func() []byte { return e.object(t, key) }
		write = func(data []byte) { e.putObject(t, key, string(data)) }
	} else {
		useBudgetStore(t)
		path := filepath.Join(filepath.Dir(os.Getenv("CARGOSHIP_BUDGET_STORE")), "budgets.reservations.json")
		read = func() []byte {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			return data
		}
		write = func(data []byte) { require.NoError(t, os.WriteFile(path, data, 0o600)) }
	}
	return func(f func(map[string]any)) {
		var doc map[string]any
		require.NoError(t, json.Unmarshal(read(), &doc))
		for _, r := range doc["reservations"].([]any) {
			f(r.(map[string]any))
		}
		data, err := json.Marshal(doc)
		require.NoError(t, err)
		write(data)
	}
}

func TestBudgetGate_NamesAReservationDatedPastWhatAGateWrites(t *testing.T) {
	for _, s3Store := range []bool{false, true} {
		t.Run(fmt.Sprintf("S3 store %v", s3Store), func(t *testing.T) {
			e := newUploadEmulator(t)
			edit := datedStore3002(t, e, s3Store)
			runBudgetCmd(t, "set", "lab", "--cost", "1000")

			// A run that stored data leaves its reservation, which is then
			// dated 2099, as a damaged store or a hand's edit dates it.
			ctx := context.Background()
			mgr, err := loadCostManager(ctx)
			require.NoError(t, err)
			hold, err := enforceBudgetCaps(ctx, io.Discard, mgr, "lab", "STANDARD", testRegion,
				budgetLoad{sizeGB: gibFor(2), objects: 1})
			require.NoError(t, err)
			nameBudgetHold(io.Discard, hold, "upload-3002")
			ranBudgetHold(io.Discard, hold, storedRun, cost.UploadLocation(e.bucket, "dated-3002"))
			endBudgetHold(io.Discard, hold)
			id := hold.ID()
			const far = "2099-01-01T00:00:00Z"
			edit(func(r map[string]any) { r["expires"], r["keep"] = far, far })
			// The reservation alone, a month of 87 GB, about $2, is over it.
			runBudgetCmd(t, "set", "lab", "--cost", "1", "--period", "lifetime")

			named := func(t *testing.T, text string) {
				t.Helper()
				name := "upload upload-3002's reservation " + id + ", made at "
				require.Contains(t, text, name)
				text = text[strings.Index(text, name):] // its own line, not the others of it
				if end := strings.Index(text, "\n"); end >= 0 {
					text = text[:end]
				}
				assert.Contains(t, text, "is dated past what a gate writes: it is counted until 2099-01-01 00:00 UTC")
				assert.Contains(t, text, "It is counted as read, erring high, until it is released")
				// #3058 review: the check before its release is delete's dry
				// run, which status gives by how its run ended, not a
				// reconcile's, which lists no failed upload's chunks, and
				// never a placeholder URL.
				assert.Contains(t, text, "Release it only once what its run stored is deleted or counted: `cargoship budget "+
					"status --global` says how to check that with delete's dry run")
				assert.NotContains(t, text, "budget reconcile")
				assert.NotContains(t, text, "s3://BUCKET/PREFIX")
			}
			t.Run("budget status", func(t *testing.T) {
				stdout, stderr, err := runSplit(t, "budget", "status", "lab")
				require.NoError(t, err, stderr)
				named(t, stdout)
				// #3058 review: and how its run ended, with its ways on.
				assert.Contains(t, stdout, "with data no record counts; held until 2099-01-01 00:00 UTC. Resuming it records it")
				assert.Contains(t, stdout, "--dry-run`", "delete's dry run, the check before a release")

				stdout, stderr, err = runSplit(t, "budget", "status", "lab", "--json")
				require.NoError(t, err, stderr)
				var status struct {
					Reservations []cost.GateReservation `json:"reservations"`
				}
				require.NoError(t, json.Unmarshal([]byte(stdout), &status))
				require.Len(t, status.Reservations, 1)
				assert.False(t, status.Reservations[0].DatedBeyond.IsZero(), "--json marks it")
				assert.True(t, status.Reservations[0].CountedUntil().Equal(time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)),
					"counted as read")
			})
			t.Run("the refusal", func(t *testing.T) {
				out, err := gatedUpload(t, e, budgetSource(t), "dated-3002-refused", "--project", "lab")
				require.Error(t, err, out)
				named(t, err.Error()+out)
				assert.Contains(t, err.Error()+out, "`cargoship budget status --global` shows each, with until when it is counted")
			})
			t.Run("its release lets the gate through", func(t *testing.T) {
				runBudgetCmd(t, "release", id)
				out, err := gatedUpload(t, e, budgetSource(t), "dated-3002-through", "--project", "lab")
				require.NoError(t, err, out)
			})
		})
	}
}
