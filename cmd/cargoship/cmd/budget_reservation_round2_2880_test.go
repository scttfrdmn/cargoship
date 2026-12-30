package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/migration"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// #2880 review, round 2: the hold's lifecycle. A hold is reserved at the
// gate, storing once its run stored data (as the pipeline's result says),
// settled once a record counts that data or none of it is left, and left,
// as its command returns, only while it is storing.

// heldLoads is, of the gate's reservations in the local budget store at
// store, how many loads each holds, by upload ID.
func heldLoads(t *testing.T, store string) map[string]int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(filepath.Dir(store), "budgets.reservations.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	var doc struct {
		Reservations []struct {
			UploadID string  `json:"upload_id"`
			Loads    [][]any `json:"loads"`
		} `json:"reservations"`
	}
	require.NoError(t, json.Unmarshal(data, &doc))
	held := map[string]int{}
	for _, r := range doc.Reservations {
		held[r.UploadID] = len(r.Loads)
	}
	return held
}

func TestRanBudgetHold_StoringOnlyOnceTheRunStoredData(t *testing.T) {
	for name, tc := range map[string]struct {
		result *pipeline.Result
		left   bool
	}{
		"the run returned no result: it failed to start":                           {nil, false},
		"it stored nothing: nothing to upload, or a signal before its first store": {&pipeline.Result{}, false},
		"its failure's cleanup deleted what it stored":                             {&pipeline.Result{StoredData: true, Cleaned: true}, false},
		"it stored data, and no record counts it":                                  {&pipeline.Result{StoredData: true}, true},
	} {
		t.Run(name, func(t *testing.T) {
			store, load := sharedCeiling(t)
			hold, err := enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
			require.NoError(t, err)
			nameBudgetHold(io.Discard, hold, "upload-9")
			ranBudgetHold(io.Discard, hold, tc.result, "")
			var warn bytes.Buffer
			endBudgetHold(&warn, hold)
			if tc.left {
				assert.Equal(t, []string{"upload-9"}, heldUploads(t, store))
				assert.Contains(t, warn.String(), "upload upload-9 stored data that no record counts")
				return
			}
			assert.Empty(t, heldUploads(t, store), "S3 holds nothing of it, so its reservation goes")
			assert.Empty(t, warn.String(), "and nothing says it stored data")
		})
	}
}

func TestRefusedRuns_NothingLeftReleasesTheReservation(t *testing.T) {
	gated := func(t *testing.T) (string, *cost.Manager, *cost.BudgetHold) {
		t.Helper()
		store, load := sharedCeiling(t)
		mgr := gateManager(t, store)
		hold, err := enforceBudgetCaps(context.Background(), io.Discard, mgr, "a", "STANDARD", "us-east-1", load)
		require.NoError(t, err)
		nameBudgetHold(io.Discard, hold, "upload-10")
		ranBudgetHold(io.Discard, hold, storedRun, "")
		return store, mgr, hold
	}
	recorder := func(mgr *cost.Manager, hold *cost.BudgetHold) func([]rootObject) bool {
		return heldRecorder(context.Background(), io.Discard, mgr, completedCost{projectID: "a", storageClass: "STANDARD",
			region: "us-east-1", uploadID: "upload-10", hold: hold})
	}
	t.Run("the delete removed it all", func(t *testing.T) {
		store, mgr, hold := gated(t)
		nothingLeft(recorder(mgr, hold))
		endBudgetHold(io.Discard, hold)
		assert.Empty(t, heldUploads(t, store))
	})
	t.Run("a listing after a failed delete finds nothing", func(t *testing.T) {
		store, mgr, hold := gated(t)
		said, counted := leftCounted(context.Background(), &listedRoots{}, "b", "p", "upload-10", recorder(mgr, hold))
		assert.Empty(t, said)
		assert.False(t, counted)
		endBudgetHold(io.Discard, hold)
		assert.Empty(t, heldUploads(t, store))
	})
	t.Run("a cycle's resume finds nothing under its upload", func(t *testing.T) {
		store, mgr, hold := gated(t)
		err := refusedCycleResume(context.Background(), &listedRoots{}, "b", "p", "upload-10", &parentChangedError{},
			errors.New("refused"), recorder(mgr, hold))
		require.ErrorContains(t, err, "Nothing was deleted")
		endBudgetHold(io.Discard, hold)
		assert.Empty(t, heldUploads(t, store))
	})
	t.Run("something is left, and its record counts it", func(t *testing.T) {
		store, mgr, hold := gated(t)
		said, counted := leftCounted(context.Background(), &listedRoots{objects: []string{"p/uploads/upload-10/chunk-0001.tar.zst"}},
			"b", "p", "upload-10", recorder(mgr, hold))
		require.True(t, counted, said)
		endBudgetHold(io.Discard, hold)
		assert.Empty(t, heldUploads(t, store))
	})
}

func TestMigrateBudget_NamesItsUploadAndReleasesAGateItSupersedes(t *testing.T) {
	store, load := sharedCeiling(t)
	// --keep-temp kept the extracted files, so `cargoship resume` can finish it.
	b := &migrateBudget{warn: io.Discard, mgr: gateManager(t, store), projectID: "a", storageClass: "STANDARD", region: "us-east-1",
		keepTemp: true}
	var cfg migration.MigratorConfig
	b.hook(&cfg)
	extracted := int64(load.sizeGB * (1 << 30))
	ctx := context.Background()
	require.NoError(t, cfg.BeforeUpload(ctx, extracted, 1, pipeline.ArchiveMembers{}))
	require.NoError(t, cfg.BeforeUpload(ctx, extracted, 1, pipeline.ArchiveMembers{}),
		"the first gate's reservation, which stored nothing, isn't counted against the second")
	assert.Equal(t, []string{""}, heldUploads(t, store), "the first is released, not left")

	cfg.UploadStarting("20261227-migrate01")
	assert.Equal(t, []string{"20261227-migrate01"}, heldUploads(t, store), "named for the migrator's upload")
	cfg.UploadRan(storedRun)
	var warn bytes.Buffer
	b.warn = &warn
	b.end()
	assert.Equal(t, []string{"20261227-migrate01"}, heldUploads(t, store), "left, named, for `cargoship resume` to replace")
	assert.Contains(t, warn.String(), "`cargoship resume 20261227-migrate01`")
}

func TestEnforceBudgetCapsEach_GivesEachUploadItsOwnReservation(t *testing.T) {
	store, load := sharedCeiling(t)
	half := load
	half.sizeGB /= 2
	ctx := context.Background()
	_, err := enforceBudgetCapsEach(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load, load)
	var be *cost.BudgetExceededError
	require.ErrorAs(t, err, &be, "checked together")

	holds, err := enforceBudgetCapsEach(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", half, half)
	require.NoError(t, err)
	require.Len(t, holds, 2)
	nameBudgetHold(io.Discard, holds[0], "dir-1")
	ranBudgetHold(io.Discard, holds[0], storedRun, "")
	holds[0].Recorded(cost.UploadRecord{})
	endBudgetHold(io.Discard, holds[0])
	nameBudgetHold(io.Discard, holds[1], "dir-2")
	ranBudgetHold(io.Discard, holds[1], storedRun, "")
	endBudgetHold(io.Discard, holds[1])
	assert.Equal(t, map[string]int{"dir-2": 1}, heldLoads(t, store), "the stopped directory's reservation holds its own load alone")
}

func TestCycleSeries_IsAWritersCyclesOfOneWatchPath(t *testing.T) {
	p := syncRunParams{writerID: "w1", bucket: "b", prefix: "base", sourcePath: "/data/a"}
	assert.Equal(t, cycleSeries(p), cycleSeries(p), "every cycle of it")
	for name, q := range map[string]syncRunParams{
		"another writer":     {writerID: "w2", bucket: "b", prefix: "base", sourcePath: "/data/a"},
		"another watch path": {writerID: "w1", bucket: "b", prefix: "base", sourcePath: "/data/b"},
		"another prefix":     {writerID: "w1", bucket: "b", prefix: "other", sourcePath: "/data/a"},
	} {
		assert.NotEqual(t, cycleSeries(p), cycleSeries(q), name)
	}
	assert.NotContains(t, cycleSeries(p), "/data/a", "the shared store names no path")

	// #2880 review, round 3: a failed cycle's data stays in S3, an upload of
	// its own, so the writer's next cycle counts its reservation.
	store, load := sharedCeiling(t)
	load.series = cycleSeries(p)
	hold, err := enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	nameBudgetHold(io.Discard, hold, "cycle-1")
	ranBudgetHold(io.Discard, hold, storedRun, "")
	var warn bytes.Buffer
	endBudgetHold(&warn, hold)
	assert.Contains(t, warn.String(), "its later cycles of the watch path keep the reservation counted")
	_, err = enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
	require.Error(t, err, "the next cycle counts what the failed one stored")
	assert.Contains(t, err.Error(), "upload cycle-1, a ghostship cycle that failed")
	assert.Len(t, heldUploads(t, store), 1)
}

func TestBudgetRelease_Unreadable(t *testing.T) {
	store, load := sharedCeiling(t)
	ctx := context.Background()
	hold, err := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	require.NoError(t, hold.Release())
	assert.ErrorContains(t, runBudgetReleaseUnreadable(ctx, io.Discard, io.Discard, store), "no budget reservation is unreadable")

	hold, err = enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
	require.NoError(t, err)
	file := filepath.Join(filepath.Dir(store), "budgets.reservations.json")
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))
	e := doc["reservations"].([]any)[0].(map[string]any)
	delete(e, "id")
	e["loads"] = "not loads"
	data, err = json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, data, 0o600))
	_ = hold.Release() // it can't find its own any more

	_, err = enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
	require.ErrorContains(t, err, "`cargoship budget release --unreadable` removes it")
	var out bytes.Buffer
	require.NoError(t, runBudgetReleaseUnreadable(ctx, &out, io.Discard, store))
	assert.Contains(t, out.String(), "✅ Released a reservation with no id")
	require.NoError(t, enforceAndRelease(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load))

	for _, args := range [][]string{{"budget", "release"}, {"budget", "release", "x", "--unreadable"}, {"budget", "release", "x", "y"}} {
		_, _, err := runSplit(t, append(args, "--store", store)...)
		require.Error(t, err, "%v", args)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", args, err)
	}
}

func TestBudgetStatus_ListsTheGateReservations(t *testing.T) {
	store, load := sharedCeiling(t)
	ctx := context.Background()
	usd := 1.0
	_, err := gateManager(t, store).UpdateProjectBudget("a", cost.BudgetLimitsUpdate{MaxBudget: &usd})
	require.NoError(t, err)
	small := load
	small.sizeGB /= 4
	running, err := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", small)
	require.NoError(t, err)
	defer func() { require.NoError(t, running.Release()) }()
	nameBudgetHold(io.Discard, running, "upload-run")
	stopped, err := enforceBudgetCaps(ctx, io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", small)
	require.NoError(t, err)
	nameBudgetHold(io.Discard, stopped, "upload-left")
	ranBudgetHold(io.Discard, stopped, storedRun, "")
	endBudgetHold(io.Discard, stopped)

	stdout, stderr, err := runSplit(t, "budget", "status", "a", "--store", store)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "Reserved:          2 by the budget gate")
	assert.Contains(t, stdout, "upload upload-run: in flight on ")
	assert.Contains(t, stdout, "upload upload-left: stopped on ")
	assert.Contains(t, stdout, "(`cargoship resume upload-left`). To delete what it stored, first check that it is your stopped run's")
	assert.Contains(t, stdout, "a second dry run of that same URL says `nothing else is stored under its uploads/upload-left/; "+
		"check the upload ID and the prefix`: then `cargoship budget release upload-left` removes the reservation")

	stdout, stderr, err = runSplit(t, "budget", "status", "a", "--store", store, "--json")
	require.NoError(t, err, stderr)
	var status struct {
		Reservations []cost.GateReservation `json:"reservations"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &status))
	require.Len(t, status.Reservations, 2)

	stdout, stderr, err = runSplit(t, "budget", "status", "--global", "--store", store)
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "upload upload-left: stopped on ", "the global budget counts it too")
}
