package cost

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #1031: two processes that each hold a Manager on the same store must not
// revert or delete each other's budgets and spend records when they save.

const gib = int64(1024 * 1024 * 1024)

// TestManager_InterleavedSavesKeepBothWriters is the local-store reproduction:
// A and B both load an empty store, then save interleaved.
func TestManager_InterleavedSavesKeepBothWriters(t *testing.T) {
	isolateBudgetStore(t)
	ctx := context.Background()

	mgrA, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	mgrB, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)

	require.NoError(t, mgrA.SetProjectBudget("proj-a", 100, 0, 0.8, 0.75))
	require.NoError(t, mgrB.SetProjectBudget("proj-b", 200, 0, 0.8, 0.75))
	require.NoError(t, mgrA.RecordCompletedUpload(ctx, "fa", gib, 0, config.StorageClassStandard, "us-east-1", "job-a", "proj-a", nil))
	require.NoError(t, mgrB.RecordCompletedUpload(ctx, "fb", gib, 0, config.StorageClassStandard, "us-east-1", "job-b", "proj-b", nil))
	require.NoError(t, mgrB.SetGlobalBudget(5000, 0, 0.8, 0.75))
	require.NoError(t, mgrA.SetProjectBudget("proj-a", 150, 0, 0.8, 0.75)) // A saves last, after B's global budget

	got, _, err := localStore{}.Load()
	require.NoError(t, err)
	assertBothWriters(t, got)
	require.NotNil(t, got.GlobalBudget, "B's global budget must survive A's later save")
	assert.Equal(t, 5000.0, got.GlobalBudget.MaxBudget)
	assert.Equal(t, 150.0, got.ProjectBudgets["proj-a"].MaxBudget, "A's own update applies")
}

// TestManager_StaleWriterDoesNotRevertBudget: B loaded proj-a=100, A then raised
// it to 300; B's unrelated save (recording an upload) must not put 100 back.
func TestManager_StaleWriterDoesNotRevertBudget(t *testing.T) {
	isolateBudgetStore(t)
	ctx := context.Background()

	seed, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, seed.SetProjectBudget("proj-a", 100, 0, 0.8, 0.75))

	mgrA, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	mgrB, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)

	require.NoError(t, mgrA.SetProjectBudget("proj-a", 300, 0, 0.8, 0.75))
	require.NoError(t, mgrB.RecordCompletedUpload(ctx, "fb", gib, 0, config.StorageClassStandard, "us-east-1", "job-b", "proj-b", nil))

	got, _, err := localStore{}.Load()
	require.NoError(t, err)
	assert.Equal(t, 300.0, got.ProjectBudgets["proj-a"].MaxBudget, "a stale writer must not revert another process's budget")
	assert.Len(t, got.Records, 1)
}

// TestManager_RemovedBudgetStaysRemoved: a budget removed by A must not be
// resurrected by B, which loaded it before the removal.
func TestManager_RemovedBudgetStaysRemoved(t *testing.T) {
	isolateBudgetStore(t)

	seed, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, seed.SetProjectBudget("gone", 100, 0, 0.8, 0.75))

	mgrA, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	mgrB, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)

	require.NoError(t, mgrA.RemoveProjectBudget("gone"))
	require.NoError(t, mgrB.SetProjectBudget("other", 5, 0, 0.8, 0.75))

	got, _, err := localStore{}.Load()
	require.NoError(t, err)
	_, resurrected := got.ProjectBudgets["gone"]
	assert.False(t, resurrected, "a budget another process removed must stay removed")
	_, hasOther := got.ProjectBudgets["other"]
	assert.True(t, hasOther)
}

// TestManager_InterleavedSavesKeepBothWriters_S3 is the shared s3:// store
// reproduction (the multi-machine case #246 exists for).
func TestManager_InterleavedSavesKeepBothWriters_S3(t *testing.T) {
	isolateBudgetStore(t)
	ctx := context.Background()
	f := newFakeS3()

	mgrA, err := newManagerWithStore(testCostConfig(), aws.Config{}, nil, newTestS3Store(f))
	require.NoError(t, err)
	mgrB, err := newManagerWithStore(testCostConfig(), aws.Config{}, nil, newTestS3Store(f))
	require.NoError(t, err)

	require.NoError(t, mgrA.SetProjectBudget("proj-a", 100, 0, 0.8, 0.75))
	require.NoError(t, mgrB.SetProjectBudget("proj-b", 200, 0, 0.8, 0.75))
	require.NoError(t, mgrA.RecordCompletedUpload(ctx, "fa", gib, 0, config.StorageClassStandard, "us-east-1", "job-a", "proj-a", nil))
	require.NoError(t, mgrB.RecordCompletedUpload(ctx, "fb", gib, 0, config.StorageClassStandard, "us-east-1", "job-b", "proj-b", nil))
	require.NoError(t, mgrA.SetProjectBudget("proj-a", 150, 0, 0.8, 0.75))

	got, _, err := newTestS3Store(f).Load()
	require.NoError(t, err)
	assertBothWriters(t, got)
	assert.Equal(t, 150.0, got.ProjectBudgets["proj-a"].MaxBudget)
}

func assertBothWriters(t *testing.T, got LedgerState) {
	t.Helper()
	assert.Contains(t, got.ProjectBudgets, "proj-a", "A's budget must survive B's save")
	assert.Contains(t, got.ProjectBudgets, "proj-b", "B's budget must survive A's save")
	jobs := map[string]bool{}
	for _, r := range got.Records {
		jobs[r.JobID] = true
	}
	assert.True(t, jobs["job-a"] && jobs["job-b"], "both processes' spend records must survive; got %v", jobs)
}

// --- an unparseable store must be refused loudly and never overwritten ---

func writeCorruptStore(t *testing.T) (string, []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "budgets.json")
	t.Setenv(budgetStoreEnvOverride, path)
	corrupt := []byte(`{"version": 1, "project_budgets": {"p": {"max_budget": 10}` + "\n") // truncated
	require.NoError(t, os.WriteFile(path, corrupt, 0600))
	return path, corrupt
}

// TestManager_CorruptStoreRefused: constructing a manager over an unparseable
// budgets.json must fail with an error naming the file (enforcement cannot be
// silently off), and nothing may overwrite the file.
func TestManager_CorruptStoreRefused(t *testing.T) {
	path, corrupt := writeCorruptStore(t)

	mgr, err := NewManager(testCostConfig(), aws.Config{}, nil)
	if err == nil {
		// Pre-#1031 the manager came up with an empty state; its next save wiped
		// every budget. Drive that save so the test shows the overwrite.
		_ = mgr.SetProjectBudget("new", 1, 0, 0.8, 0.75)
	}
	after, rErr := os.ReadFile(path)
	require.NoError(t, rErr)
	assert.Equal(t, string(corrupt), string(after), "an unparseable store must be preserved byte-for-byte")
	if assert.Error(t, err, "an unparseable store must be refused, not treated as empty") {
		assert.Contains(t, err.Error(), path, "the error must name the file")
	}
}

// TestManager_StoreCorruptedMidRunNotOverwritten: the store became unparseable
// after the manager loaded it; the next save must fail and leave it alone.
func TestManager_StoreCorruptedMidRunNotOverwritten(t *testing.T) {
	isolateBudgetStore(t)
	mgr, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)

	path, corrupt := writeCorruptStore(t)
	err = mgr.SetProjectBudget("p", 1, 0, 0.8, 0.75)

	after, rErr := os.ReadFile(path)
	require.NoError(t, rErr)
	assert.Equal(t, string(corrupt), string(after), "a save must never overwrite an unparseable store")
	if assert.Error(t, err, "a save over an unparseable store must fail") {
		assert.Contains(t, err.Error(), path)
	}
}

// TestLocalStore_SaveRefusesToOverwriteCorrupt: the store-level invariant, for
// any caller (including the s3 store's local mirror).
func TestLocalStore_SaveRefusesToOverwriteCorrupt(t *testing.T) {
	path, corrupt := writeCorruptStore(t)

	err := localStore{}.Save(LedgerState{Version: StoreVersion}, "")

	after, rErr := os.ReadFile(path)
	require.NoError(t, rErr)
	assert.Equal(t, string(corrupt), string(after))
	assert.Error(t, err)
}

// --- local store compare-and-swap and lock ---

func TestLocalStore_StaleTokenConflicts(t *testing.T) {
	isolateBudgetStore(t)
	store := localStore{}

	_, tokA, err := store.Load()
	require.NoError(t, err)
	assert.Equal(t, localTokenAbsent, tokA)
	_, tokB, err := store.Load()
	require.NoError(t, err)

	require.NoError(t, store.Save(LedgerState{ProjectBudgets: map[string]config.ProjectBudget{"a": {ProjectID: "a"}}}, tokA))
	err = store.Save(LedgerState{ProjectBudgets: map[string]config.ProjectBudget{"b": {ProjectID: "b"}}}, tokB)
	require.ErrorIs(t, err, ErrBudgetStoreConflict, "B's token predates A's write")

	got, _, err := store.Load()
	require.NoError(t, err)
	assert.Contains(t, got.ProjectBudgets, "a", "the rejected write changed nothing")
	assert.NotContains(t, got.ProjectBudgets, "b")
}

func TestLocalStore_CorruptLoadMatchesSentinel(t *testing.T) {
	path, _ := writeCorruptStore(t)
	_, _, err := localStore{}.Load()
	require.ErrorIs(t, err, ErrBudgetStoreCorrupt)
	assert.Contains(t, err.Error(), path)
}

func TestLocalStore_WaitsForLiveLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budgets.json")
	t.Setenv(budgetStoreEnvOverride, path)
	lock := path + ".lock"
	require.NoError(t, os.WriteFile(lock, []byte("123\n"), 0600))

	// releasing flips BEFORE the lock is removed, so a Save that waited for the
	// lock always sees it set. The old version closed a channel AFTER the
	// remove: a Save could take the lock and return in between, and the check
	// failed spuriously under load. A Save that ignores the lock still returns
	// while releasing is false, which is what this test catches.
	var releasing atomic.Bool
	go func() {
		time.Sleep(50 * time.Millisecond)
		releasing.Store(true)
		_ = os.Remove(lock)
	}()
	require.NoError(t, localStore{}.Save(LedgerState{}, ""), "a released lock lets the writer through")
	if !releasing.Load() {
		t.Fatal("Save went through while another writer held the lock")
	}
	_, err := os.Stat(lock)
	assert.True(t, os.IsNotExist(err), "the writer releases its own lock")
}

func TestLocalStore_StaleLockIsBroken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budgets.json")
	t.Setenv(budgetStoreEnvOverride, path)
	lock := path + ".lock"
	require.NoError(t, os.WriteFile(lock, []byte("123\n"), 0600))
	old := time.Now().Add(-2 * storeLockStaleAfter)
	require.NoError(t, os.Chtimes(lock, old, old))

	require.NoError(t, localStore{}.Save(LedgerState{}, ""), "a crashed writer's lock must not block forever")
}

// --- delta / merge ---

func rec(job string, sec int64) CostRecord {
	return CostRecord{Timestamp: time.Unix(sec, 0).UTC(), JobID: job, FileName: job, ProjectID: "p", Cost: 1}
}

func TestLedgerDelta_ApplyTo(t *testing.T) {
	baseState := LedgerState{
		ProjectBudgets: map[string]config.ProjectBudget{
			"keep":   {ProjectID: "keep", MaxBudget: 1},
			"change": {ProjectID: "change", MaxBudget: 1},
			"drop":   {ProjectID: "drop", MaxBudget: 1},
		},
		Records: []CostRecord{rec("old", 1), rec("purged", 2)},
	}
	base := fingerprintLedger(baseState)
	gb := &config.GlobalBudget{MaxBudget: 9}
	cur := LedgerState{
		ProjectBudgets: map[string]config.ProjectBudget{
			"keep":   {ProjectID: "keep", MaxBudget: 1},
			"change": {ProjectID: "change", MaxBudget: 2},
			"new":    {ProjectID: "new", MaxBudget: 3},
		},
		Records:      []CostRecord{rec("old", 1), rec("mine", 3)},
		GlobalBudget: gb,
	}
	d := diffLedger(base, cur)
	require.False(t, d.empty())

	// Another process meanwhile: changed "keep", set "theirs", added a record,
	// and configured alerts.
	fresh := LedgerState{
		ProjectBudgets: map[string]config.ProjectBudget{
			"keep":   {ProjectID: "keep", MaxBudget: 7},
			"change": {ProjectID: "change", MaxBudget: 1},
			"drop":   {ProjectID: "drop", MaxBudget: 1},
			"theirs": {ProjectID: "theirs", MaxBudget: 4},
		},
		Records:     []CostRecord{rec("old", 1), rec("purged", 2), rec("their", 4)},
		AlertConfig: &BudgetAlertConfig{Enabled: true},
	}
	out := d.applyTo(fresh)

	assert.Equal(t, 7.0, out.ProjectBudgets["keep"].MaxBudget, "untouched by us: theirs wins")
	assert.Equal(t, 2.0, out.ProjectBudgets["change"].MaxBudget, "our change applies")
	assert.Equal(t, 3.0, out.ProjectBudgets["new"].MaxBudget)
	assert.Equal(t, 4.0, out.ProjectBudgets["theirs"].MaxBudget)
	assert.NotContains(t, out.ProjectBudgets, "drop")
	var jobs []string
	for _, r := range out.Records {
		jobs = append(jobs, r.JobID)
	}
	assert.ElementsMatch(t, []string{"old", "their", "mine"}, jobs)
	assert.Equal(t, gb, out.GlobalBudget)
	require.NotNil(t, out.AlertConfig, "an alert config we did not touch is kept")
	assert.True(t, out.AlertConfig.Enabled)

	// Applying again (a retry after a partial write) does not duplicate ours.
	again := d.applyTo(out)
	assert.Len(t, again.Records, 3)
}

func TestLedgerDelta_DuplicateKeysAreCounted(t *testing.T) {
	r := rec("same", 1)
	base := fingerprintLedger(LedgerState{Records: []CostRecord{r}})
	d := diffLedger(base, LedgerState{Records: []CostRecord{r, r, r}})
	assert.Len(t, d.addedRecords, 2, "occurrences beyond the baseline are new")
	out := d.applyTo(LedgerState{Records: []CostRecord{r}})
	assert.Len(t, out.Records, 3)
}

func TestLedgerDelta_EmptyWhenUnchanged(t *testing.T) {
	s := LedgerState{
		ProjectBudgets: map[string]config.ProjectBudget{"p": {ProjectID: "p", MaxBudget: 1}},
		Records:        []CostRecord{rec("a", 1)},
		GlobalBudget:   &config.GlobalBudget{MaxBudget: 2},
	}
	assert.True(t, diffLedger(fingerprintLedger(s), s).empty())
}

func TestTrimLedger_KeepsNewest(t *testing.T) {
	records := make([]CostRecord, 0, maxLedgerRecords+2)
	records = append(records, rec("newest", int64(maxLedgerRecords+10)))
	for i := 0; i < maxLedgerRecords+1; i++ {
		records = append(records, rec(fmt.Sprintf("r%d", i), int64(i)))
	}
	out, carried := trimLedger(records, len(records), maxLedgerRecords, nil)
	require.Len(t, out, maxLedgerRecords)
	assert.Equal(t, "newest", out[len(out)-1].JobID)
	assert.Equal(t, "r2", out[0].JobID, "the two oldest are dropped")
	assert.Equal(t, CarriedTotals{Records: 2, Operations: 2, Cost: 2, First: time.Unix(0, 0).UTC(), Last: time.Unix(1, 0).UTC()}, carried["p"],
		"and carried forward (#1275)")
}

// TestTrimLedger_NeverFoldsThisSavesRecords: a save trims the oldest records it
// read from the store, never its own additions, even older ones: a partly
// applied s3 save finds its additions among the store's records on retry, so
// one folded away would be appended again (#1275).
func TestTrimLedger_NeverFoldsThisSavesRecords(t *testing.T) {
	records := make([]CostRecord, 0, maxLedgerRecords+2)
	for i := 0; i < maxLedgerRecords; i++ {
		records = append(records, rec(fmt.Sprintf("r%d", i), int64(100+i)))
	}
	records = append(records, rec("mine-old", 1), rec("mine-older", 0))
	out, carried := trimLedger(records, maxLedgerRecords, maxLedgerRecords, nil)
	require.Len(t, out, maxLedgerRecords)
	assert.Equal(t, 2, carried["p"].Records)
	assert.Equal(t, time.Unix(100, 0).UTC(), carried["p"].First, "the two oldest persisted records are folded")
	jobs := map[string]bool{}
	for _, r := range out {
		jobs[r.JobID] = true
	}
	assert.True(t, jobs["mine-old"] && jobs["mine-older"], "this save's additions are kept")

	// A save adding more than the cap folds every persisted record and keeps
	// its own: the ledger stays over the cap until a later save.
	big := make([]CostRecord, 0, maxLedgerRecords+3)
	big = append(big, rec("persisted", 5))
	for i := 0; i < maxLedgerRecords+2; i++ {
		big = append(big, rec(fmt.Sprintf("n%d", i), int64(i)))
	}
	out, carried = trimLedger(big, 1, maxLedgerRecords, map[string]CarriedTotals{"p": {Records: 7, Cost: 7}})
	assert.Len(t, out, maxLedgerRecords+2)
	assert.Equal(t, 8, carried["p"].Records, "folded into the carried totals passed in")
	assert.InDelta(t, 8.0, carried["p"].Cost, 1e-9)
}

// TestLedgerDelta_TrimCarriesForwardOnce: applyTo folds what it trims into the
// carried totals it read, and applying the same delta again (a retry after a
// partial write) neither re-adds the record nor re-folds anything.
func TestLedgerDelta_TrimCarriesForwardOnce(t *testing.T) {
	persisted := make([]CostRecord, maxLedgerRecords)
	for i := range persisted {
		persisted[i] = rec(fmt.Sprintf("r%d", i), int64(10+i))
	}
	base := fingerprintLedger(LedgerState{Records: persisted})
	cur := LedgerState{Records: append(append([]CostRecord{}, persisted...), rec("mine", 1))}
	d := diffLedger(base, cur)

	fresh := LedgerState{Records: persisted, Carried: map[string]CarriedTotals{"p": {Records: 5, Cost: 5, First: time.Unix(2, 0).UTC(), Last: time.Unix(3, 0).UTC()}}}
	out := d.applyTo(fresh)
	require.Len(t, out.Records, maxLedgerRecords)
	assert.Equal(t, 6, out.Carried["p"].Records)
	assert.Equal(t, time.Unix(2, 0).UTC(), out.Carried["p"].First)
	assert.Equal(t, time.Unix(10, 0).UTC(), out.Carried["p"].Last, "the oldest persisted record, not ours")
	assert.Equal(t, 5, fresh.Carried["p"].Records, "the state read is not written into")

	again := d.applyTo(out)
	assert.Len(t, again.Records, maxLedgerRecords)
	assert.Equal(t, out.Carried, again.Carried, "a retry folds nothing more")
	total := again.Carried["p"].Cost
	for _, r := range again.Records {
		total += r.Cost
	}
	assert.InDelta(t, float64(5+maxLedgerRecords+1), total, 1e-9, "every record counted once")
}

func TestSaveMerged_LocalStore(t *testing.T) {
	isolateBudgetStore(t)
	d := diffLedger(fingerprintLedger(LedgerState{}), LedgerState{
		ProjectBudgets: map[string]config.ProjectBudget{"p": {ProjectID: "p", MaxBudget: 1}},
	})
	require.NoError(t, saveMerged(localStore{}, d, noWait))
	got, _, err := localStore{}.Load()
	require.NoError(t, err)
	assert.Contains(t, got.ProjectBudgets, "p")
}

// TestManager_SaveSkipsWhenNothingChanged: a save with no changes writes nothing.
func TestManager_SaveSkipsWhenNothingChanged(t *testing.T) {
	isolateBudgetStore(t)
	mgr, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, mgr.saveState())
	path, err := budgetStorePath()
	require.NoError(t, err)
	_, err = os.Stat(path)
	assert.True(t, os.IsNotExist(err), "no change, no write")
}

// TestManager_ConcurrentGoroutineWriters hammers one local store from several
// managers at once; every budget and record must land.
func TestManager_ConcurrentGoroutineWriters(t *testing.T) {
	isolateBudgetStore(t)
	ctx := context.Background()
	const writers = 6

	mgrs := make([]*Manager, writers)
	for i := range mgrs {
		m, err := NewManager(testCostConfig(), aws.Config{}, nil)
		require.NoError(t, err)
		mgrs[i] = m
	}
	var wg sync.WaitGroup
	errs := make(chan error, writers*2)
	for i, m := range mgrs {
		wg.Add(1)
		go func(i int, m *Manager) {
			defer wg.Done()
			id := fmt.Sprintf("proj-%d", i)
			errs <- m.SetProjectBudget(id, float64(i+1), 0, 0.8, 0.75)
			errs <- m.RecordCompletedUpload(ctx, id, gib, 0, config.StorageClassStandard, "us-east-1", "job-"+id, id, nil)
		}(i, m)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	got, _, err := localStore{}.Load()
	require.NoError(t, err)
	assert.Len(t, got.ProjectBudgets, writers)
	assert.Len(t, got.Records, writers)
}

func TestJitterBounds(t *testing.T) {
	assert.Zero(t, jitter(0))
	assert.Zero(t, jitter(-time.Second))
	const limit = 10 * time.Millisecond
	for i := 0; i < 200; i++ {
		j := jitter(limit)
		require.GreaterOrEqual(t, j, time.Duration(0))
		require.LessOrEqual(t, j, limit)
	}
}
