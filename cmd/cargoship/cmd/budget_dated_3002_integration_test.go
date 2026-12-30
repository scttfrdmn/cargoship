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
		// #3058 review, round 3: and one its run holds, as the store says,
		// dated far ahead, which never stops being held, whose run is gone.
		// Round 5: and a left one whose upload completed, whose record
		// status gave twice, differently.
		for _, kind := range []string{"left", "held", "completed"} {
			t.Run(fmt.Sprintf("S3 store %v, %s", s3Store, kind), func(t *testing.T) {
				datedReservation3002(t, s3Store, kind)
			})
		}
	}
}

// datedReservation3002 is TestBudgetGate_NamesAReservationDatedPastWhatAGateWrites
// for a local store, or an s3:// one, of a reservation of kind: one its
// run left, "left", or holds, as the store says, "held", or left with its
// upload completed, "completed".
func datedReservation3002(t *testing.T, s3Store bool, kind string) {
	held := kind == "held"
	e := newUploadEmulator(t)
	edit := datedStore3002(t, e, s3Store)
	runBudgetCmd(t, "set", "lab", "--cost", "1000")

	// A run that stored data leaves its reservation, which is then dated
	// 2099, as a damaged store or a hand's edit dates it; held, it is
	// unleft too, as a run that died holding it leaves it.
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
	location := cost.UploadLocation(e.bucket, "dated-3002")
	edit(func(r map[string]any) {
		r["expires"], r["keep"] = far, far
		switch kind {
		case "held":
			// Round 4: with its location recorded, so its ways on give
			// the commands at it.
			delete(r, "left")
			r["location"] = location
		case "completed":
			r["completed"], r["location"] = r["made"], location
		}
	})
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
		assert.Contains(t, text, "It is counted as read, erring high")
		// #3058 review: the checks before its release are those status
		// gives for how its run ended, not a reconcile's, which lists no
		// failed upload's chunks, and never a placeholder URL. Round 3:
		// nor delete's dry run by name, which a completed one's aren't;
		// and one its run holds has its ways on once that run is gone,
		// with the release of its own id, as its upload's keeps it.
		assert.NotContains(t, text, "delete's dry run")
		assert.NotContains(t, text, "s3://BUCKET/PREFIX")
		if held {
			// Round 4: a second reading's same expiry; round 5, which only
			// sends the user to its host, as a run that can't reach the
			// store looks the same. Its ways on at its recorded location,
			// its release by its own id.
			assert.Contains(t, text, "don't release it: what that run stores would be counted by nothing until its next "+
				"renewal writes it back. If `cargoship budget status --global`, 15 minutes from now or later, still shows "+
				"it renewed until 2099-01-01 00:00 UTC, no renewal of it has landed: its run is gone, or can't reach the "+
				"budget store")
			assert.Contains(t, text, ". Only once no run on ")
			assert.Contains(t, text, "(`cargoship resume upload-3002`) finishes it")
			assert.Contains(t, text, "`"+cost.CheckUploadCommand(location, "upload-3002")+"` tells whether it completed")
			assert.Contains(t, text, "after the checks `cargoship budget release --help` gives. A dry run that fails "+
				"can't tell: find out why first. Once what its run stored is counted, recorded or deleted, `"+
				cost.ReleaseCommand(id)+"`, its own ID, removes the reservation")
			return
		}
		if kind == "completed" {
			requireInOrder(t, text, "Its upload completed at ", "record it, not delete it",
				"`cargoship budget reconcile lab --location "+location+" --adopt` is a dry run of its record",
				"`cargoship budget reconcile lab --location "+location+" --adopt --apply` records it",
				"`"+cost.ReleaseCommand(id)+"`, its own ID, removes the reservation")
			return
		}
		assert.NotContains(t, text, "budget reconcile")
		assert.Contains(t, text, "until it is released. Release it only once what its run stored is deleted or counted: "+
			"`cargoship budget status --global` gives the ways on for how its run ended, each with its checks first")
	}
	t.Run("budget status", func(t *testing.T) {
		stdout, stderr, err := runSplit(t, "budget", "status", "lab")
		require.NoError(t, err, stderr)
		named(t, stdout)
		switch kind {
		case "held":
			assert.Contains(t, stdout, "in flight on ")
		case "completed": // round 5: one record, its dry run first, and one release
			assert.Equal(t, 2, strings.Count(stdout, "budget reconcile"), "its dry run and its --apply:\n%s", stdout)
			assert.NotContains(t, stdout, "`cargoship budget release upload-3002`")
		default:
			// #3058 review: and how its run ended, with its ways on.
			assert.Contains(t, stdout, "with data no record counts; held until 2099-01-01 00:00 UTC. Resuming it records it")
			assert.Contains(t, stdout, "--dry-run`", "delete's dry run, the check before a release")
		}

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
		if kind == "completed" {
			assert.Equal(t, 2, strings.Count(err.Error(), "budget reconcile"), "one record:\n%s", err.Error())
		}
	})
	if kind == "completed" {
		// Round 6: and a volume quota's, which gave leftReservationText's
		// record too, --apply with no dry run.
		t.Run("a volume quota's refusal", func(t *testing.T) {
			runBudgetCmd(t, "set", "lab", "--cost", "1000", "--volume", "1")
			defer runBudgetCmd(t, "set", "lab", "--cost", "1", "--volume", "0")
			out, err := gatedUpload(t, e, budgetSource(t), "dated-3002-volume", "--project", "lab")
			require.Error(t, err, out)
			require.Contains(t, err.Error(), "volume quota exceeded")
			named(t, err.Error()+out)
			assert.Equal(t, 2, strings.Count(err.Error(), "budget reconcile"), "one record:\n%s", err.Error())
			assert.NotContains(t, err.Error(), "`cargoship budget release upload-3002`", "its own id's release, the one it gives")
		})
	}
	if held {
		t.Run("its upload's id keeps it", func(t *testing.T) { // as the text says: its own id removes it
			_, stderr, err := runSplit(t, "budget", "release", "upload-3002")
			require.Error(t, err)
			assert.Contains(t, stderr, "`"+cost.ReleaseCommand(id)+"` removes it all the same")
		})
	}
	t.Run("its release lets the gate through", func(t *testing.T) {
		runBudgetCmd(t, "release", id)
		out, err := gatedUpload(t, e, budgetSource(t), "dated-3002-through", "--project", "lab")
		require.NoError(t, err, out)
	})
}
