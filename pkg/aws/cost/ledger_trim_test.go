package cost

import (
	"encoding/json"
	"errors"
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

// #1275: the persisted ledger is capped at maxLedgerRecords and the oldest
// records are trimmed. Budgets are cumulative, so a trim that simply dropped
// records lowered the enforced totals and loosened every ceiling. A trim must
// never lower a project's or the global totals, nor move a project's
// period_start or change its burn rate.

// ledgerView is what budget status and enforcement read from a Manager.
type ledgerView struct {
	pSpend, pVolume    float64
	qSpend             float64
	spend, volume      float64
	periodStart        string
	daysElapsed        int
	burn, volumeBurn   float64
	projects           []string
	qFirst             time.Time
	pBlocked, gBlocked bool
}

func viewLedger(t *testing.T, m *Manager) ledgerView {
	t.Helper()
	st, err := m.GetProjectBudgetStatus("p")
	require.NoError(t, err)
	v := ledgerView{
		pSpend:      m.GetReporter().GetProjectCosts("p"),
		pVolume:     m.GetReporter().GetProjectVolume("p"),
		qSpend:      m.GetReporter().GetProjectCosts("q"),
		spend:       m.GetGlobalTeamBudgetStatus().CurrentSpend,
		volume:      m.GetGlobalTeamBudgetStatus().CurrentVolumeGB,
		periodStart: st.PeriodStart,
		daysElapsed: st.DaysElapsed,
		burn:        st.DailyBurnRate,
		volumeBurn:  st.DailyVolumeBurnRate,
		projects:    m.GetReporter().ListProjects(),
		pBlocked:    m.CheckProjectBudget("p", 1) != nil,
		gBlocked:    m.checkGlobalBudgetCeiling(1) != nil,
	}
	if qs, err := m.GetReporter().GetProjectSummary("q"); err == nil {
		v.qFirst = qs.FirstUpload
	}
	return v
}

func assertSameLedgerView(t *testing.T, want, got ledgerView, what string) {
	t.Helper()
	assert.InDelta(t, want.pSpend, got.pSpend, 1e-6, "%s: project spend", what)
	assert.InDelta(t, want.pVolume, got.pVolume, 1e-6, "%s: project volume", what)
	assert.InDelta(t, want.qSpend, got.qSpend, 1e-6, "%s: spend of a project whose every record was trimmed", what)
	assert.InDelta(t, want.spend, got.spend, 1e-6, "%s: global spend", what)
	assert.InDelta(t, want.volume, got.volume, 1e-6, "%s: global volume", what)
	assert.Equal(t, want.periodStart, got.periodStart, "%s: period_start is the first record, trimmed or not", what)
	assert.Equal(t, want.daysElapsed, got.daysElapsed, "%s: days of history", what)
	assert.InDelta(t, want.burn, got.burn, 1e-9, "%s: burn rate", what)
	assert.InDelta(t, want.volumeBurn, got.volumeBurn, 1e-9, "%s: volume burn rate", what)
	assert.Equal(t, want.projects, got.projects, "%s: projects listed", what)
	assert.True(t, want.qFirst.Equal(got.qFirst), "%s: first upload of a trimmed project: want %v, got %v", what, want.qFirst, got.qFirst)
	assert.Equal(t, want.pBlocked, got.pBlocked, "%s: project ceiling", what)
	assert.Equal(t, want.gBlocked, got.gBlocked, "%s: global ceiling", what)
}

// TestLedgerTrim_TotalsSurviveTheCap is the #1275 reproduction: 10,003 records
// (one unprojected, one for q, 10,001 for p), the three oldest trimmed by the
// save. Every total and ceiling must read the same before the save, in the
// saving process after it, and in a new process that loads the trimmed store.
func TestLedgerTrim_TotalsSurviveTheCap(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	// p will have $105 and 10.5 GB, everything $112 and 11.2 GB: a $1 upload
	// breaks both cost ceilings, and 89.6 GB breaks p's volume quota.
	require.NoError(t, m.SetGlobalBudget(112.5, 1000, 0.8, 0.75))
	require.NoError(t, m.SetProjectBudget("p", 105.5, 100, 0.8, 0.75))

	now := time.Now()
	noon := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location())
	r := m.GetReporter()
	// The three oldest: these are the ones the cap trims.
	r.RecordCost(CostRecord{JobID: "none", Cost: 3, SizeGB: 0.3, Timestamp: noon.AddDate(0, 0, -70)})
	r.RecordCost(CostRecord{JobID: "q-only", ProjectID: "q", Cost: 4, SizeGB: 0.4, Timestamp: noon.AddDate(0, 0, -65)})
	r.RecordCost(CostRecord{JobID: "p-first", ProjectID: "p", Cost: 5, SizeGB: 0.5, Timestamp: noon.AddDate(0, 0, -60)})
	// Then 10,000 more for p, a minute apart, starting 20 days ago.
	bulk := noon.AddDate(0, 0, -20)
	const n = maxLedgerRecords
	for i := 0; i < n; i++ {
		if i == n-1000 {
			// Persist most of it first, so the trim below cuts persisted records.
			require.NoError(t, m.saveState())
		}
		r.RecordCost(CostRecord{JobID: fmt.Sprintf("p-%d", i), ProjectID: "p", Cost: 0.01, SizeGB: 0.001, Timestamp: bulk.Add(time.Duration(i) * time.Minute)})
	}
	before := viewLedger(t, m)
	require.InDelta(t, 105.0, before.pSpend, 1e-6)
	require.InDelta(t, 112.0, before.spend, 1e-6)
	require.True(t, before.pBlocked && before.gBlocked, "the setup must put both ceilings within $1")
	require.Error(t, m.CheckProjectVolumeQuota("p", 89.6))

	require.NoError(t, m.saveState()) // 10,003 records: the oldest three are trimmed

	stored, _, err := localStore{}.Load()
	require.NoError(t, err)
	require.Len(t, stored.Records, maxLedgerRecords, "the save trims to the cap")

	assertSameLedgerView(t, before, viewLedger(t, m), "saving process")

	reloaded, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	assertSameLedgerView(t, before, viewLedger(t, reloaded), "after reload")
	assert.Error(t, reloaded.CheckProjectVolumeQuota("p", 89.6), "the volume quota must not loosen either")
}

// seedLedgerAtCap writes a store holding exactly maxLedgerRecords records of
// $1 and 1 GB for project p, all older than anything a test records later.
func seedLedgerAtCap(t *testing.T, store BudgetStore) {
	t.Helper()
	seedLedger(t, store, maxLedgerRecords)
}

// seedLedger is seedLedgerAtCap for a ledger of n records.
func seedLedger(t *testing.T, store BudgetStore, n int) {
	t.Helper()
	old := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	records := make([]CostRecord, n)
	for i := range records {
		records[i] = CostRecord{JobID: fmt.Sprintf("seed-%d", i), ProjectID: "p", Cost: 1, SizeGB: 1, Currency: "USD", Timestamp: old.Add(time.Duration(i) * time.Second)}
	}
	require.NoError(t, store.Save(LedgerState{Version: StoreVersion, Records: records}, ""))
}

// recordN records n $1, 1 GB uploads for project p on m, without saving.
func recordN(m *Manager, tag string, n int) {
	for i := 0; i < n; i++ {
		m.GetReporter().RecordCost(CostRecord{JobID: fmt.Sprintf("%s-%d", tag, i), ProjectID: "p", Cost: 1, SizeGB: 1, Currency: "USD"})
	}
}

// TestLedgerTrim_StaleWritersDoNotLoseOrDoubleCount: two processes load the
// same store at the cap; each records uploads and saves, the second from a view
// that predates the first's trim. Both trims must carry their records forward,
// and the second must not count the first's carried totals twice.
func TestLedgerTrim_StaleWritersDoNotLoseOrDoubleCount(t *testing.T) {
	isolateBudgetStore(t)
	seedLedgerAtCap(t, localStore{})

	mgrA, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	mgrB, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)

	recordN(mgrA, "a", 3)
	require.NoError(t, mgrA.saveState())
	recordN(mgrB, "b", 2)
	require.NoError(t, mgrB.saveState())
	recordN(mgrA, "a2", 4) // A again, its baseline now behind B's save
	require.NoError(t, mgrA.saveState())

	got, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	want := float64(maxLedgerRecords + 9)
	assert.InDelta(t, want, got.GetReporter().GetProjectCosts("p"), 1e-6)
	assert.InDelta(t, want, got.GetReporter().GetProjectVolume("p"), 1e-6)
	assert.InDelta(t, want, got.totalSpend(), 1e-6)
	assert.InDelta(t, want, got.totalVolumeGB(), 1e-6)

	stored, _, err := localStore{}.Load()
	require.NoError(t, err)
	assert.Len(t, stored.Records, maxLedgerRecords)
}

// TestLedgerTrim_ConcurrentWriters hammers a store at the cap from several
// managers at once (each save conflicts with the others and retries); every
// trimmed record must be carried forward exactly once. The cap is lowered: at
// 10,000 records a save under the race detector holds the store lock for
// seconds, and the queued writers give up waiting for it.
//
// #3091: 6 writers of 3 saves each ran out of a save's maxMergeSaveAttempts
// at a load average of 9. A save loses an attempt only to another writer's
// save made between its read and its write, and its next attempt reads after
// that save, so it loses at most as many attempts as there are other
// writers' saves: 15 there. With fewer than minMergeSaveAttempts, as here,
// none runs out, however slow the machine. Every writer's first save reads
// the store before any of them writes (contendedStore), so every one of them
// but one conflicts, and retries from a fresh read.
func TestLedgerTrim_ConcurrentWriters(t *testing.T) {
	isolateBudgetStore(t)
	const limit, writers, each = 25, 4, 2
	require.Less(t, (writers-1)*each, minMergeSaveAttempts, "no save can lose every attempt")
	seedLedger(t, localStore{}, limit)

	var loaded sync.WaitGroup
	loaded.Add(writers)
	var conflicts atomic.Int64
	mgrs := make([]*Manager, writers)
	for i := range mgrs {
		m, err := NewManager(testCostConfig(), aws.Config{}, nil)
		require.NoError(t, err)
		m.ledgerCap = limit
		m.store = &contendedStore{BudgetStore: localStore{}, loaded: &loaded, conflicts: &conflicts}
		mgrs[i] = m
	}
	var wg sync.WaitGroup
	errs := make(chan error, writers*each)
	for i, m := range mgrs {
		wg.Add(1)
		go func(i int, m *Manager) {
			defer wg.Done()
			for j := 0; j < each; j++ {
				recordN(m, fmt.Sprintf("w%d-%d", i, j), 1)
				errs <- m.saveState()
			}
		}(i, m)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	assert.GreaterOrEqual(t, conflicts.Load(), int64(writers-1), "each first save but one conflicts, and retries")

	got, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	want := float64(limit + writers*each)
	assert.InDelta(t, want, got.GetReporter().GetProjectCosts("p"), 1e-6)
	assert.InDelta(t, want, got.totalSpend(), 1e-6)

	stored, _, err := localStore{}.Load()
	require.NoError(t, err)
	assert.Len(t, stored.Records, limit)
	assert.Equal(t, writers*each, stored.Carried["p"].Records, "each trimmed record carried forward once")
}

// contendedStore is the store of one writer of
// TestLedgerTrim_ConcurrentWriters: its first Load returns only once every
// writer's first Load has read the store, so no writer has saved since, and
// it counts the Saves another writer's save got in before.
type contendedStore struct {
	BudgetStore
	first     sync.Once
	loaded    *sync.WaitGroup
	conflicts *atomic.Int64
}

// Load reads the store, the first time waiting for every writer's first read.
func (s *contendedStore) Load() (LedgerState, Token, error) {
	state, tok, err := s.BudgetStore.Load()
	s.first.Do(func() {
		s.loaded.Done()
		s.loaded.Wait()
	})
	return state, tok, err
}

// Save saves state, counting a conflict.
func (s *contendedStore) Save(state LedgerState, token Token) error {
	err := s.BudgetStore.Save(state, token)
	if errors.Is(err, ErrBudgetStoreConflict) {
		s.conflicts.Add(1)
	}
	return err
}

// TestLedgerTrim_S3PartialWriteAndStaleWriter is the shared s3:// store case:
// p and q have budgets, so a save writes three objects. A's first save writes
// the project objects and then loses the race on global.json; it re-reads the
// half-written store and retries. B saves from a view older than both.
func TestLedgerTrim_S3PartialWriteAndStaleWriter(t *testing.T) {
	isolateBudgetStore(t)
	f := newFakeS3()
	seedLedgerAtCap(t, newTestS3Store(f))

	mgrA, err := newManagerWithStore(testCostConfig(), aws.Config{}, nil, newTestS3Store(f))
	require.NoError(t, err)
	mgrA.saveWait = noWait
	mgrB, err := newManagerWithStore(testCostConfig(), aws.Config{}, nil, newTestS3Store(f))
	require.NoError(t, err)
	mgrB.saveWait = noWait
	require.NoError(t, mgrA.SetProjectBudget("p", 0, 0, 0.8, 0.75))
	require.NoError(t, mgrA.SetProjectBudget("q", 0, 0, 0.8, 0.75))

	recordN(mgrA, "a", 2)
	mgrA.GetReporter().RecordCost(CostRecord{JobID: "a-q", ProjectID: "q", Cost: 1, SizeGB: 1, Currency: "USD"})
	mgrA.GetReporter().RecordCost(CostRecord{JobID: "a-none", Cost: 1, SizeGB: 1, Currency: "USD"})
	globalKey := newTestS3Store(f).globalKey()
	f.mu.Lock()
	f.fail412On[globalKey] = f.putCount[globalKey] + 1
	f.mu.Unlock()
	require.NoError(t, mgrA.saveState())

	recordN(mgrB, "b", 3)
	require.NoError(t, mgrB.saveState())

	got, err := newManagerWithStore(testCostConfig(), aws.Config{}, nil, newTestS3Store(f))
	require.NoError(t, err)
	assert.InDelta(t, float64(maxLedgerRecords+5), got.GetReporter().GetProjectCosts("p"), 1e-6)
	assert.InDelta(t, 1.0, got.GetReporter().GetProjectCosts("q"), 1e-6)
	assert.InDelta(t, float64(maxLedgerRecords+7), got.totalSpend(), 1e-6)
	assert.InDelta(t, float64(maxLedgerRecords+7), got.totalVolumeGB(), 1e-6)

	stored, _, err := newTestS3Store(f).Load()
	require.NoError(t, err)
	assert.Len(t, stored.Records, maxLedgerRecords)
}

// TestS3Store_CarriedRoutesWithRecords: a budgeted project's carried totals
// live in its object, everything else's in global.json, and Load reassembles
// them.
func TestS3Store_CarriedRoutesWithRecords(t *testing.T) {
	f := newFakeS3()
	store := newTestS3Store(f)
	at := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	want := map[string]CarriedTotals{
		"p": {Records: 4, Cost: 4, SizeGB: 2, First: at, Last: at.AddDate(0, 0, 1)},
		"q": {Records: 2, Cost: 1, SizeGB: 1, First: at, Last: at},
		"":  {Records: 1, Cost: 9, SizeGB: 3, First: at, Last: at},
	}
	require.NoError(t, store.Save(LedgerState{
		Version:        StoreVersion,
		ProjectBudgets: map[string]config.ProjectBudget{"p": {ProjectID: "p", MaxBudget: 10}},
		Carried:        want,
	}, ""))

	var pd projectDoc
	require.NoError(t, json.Unmarshal(f.objects[".cargoship/projects/p.json"], &pd))
	require.NotNil(t, pd.Carried)
	assert.Equal(t, want["p"], *pd.Carried)
	var gd globalDoc
	require.NoError(t, json.Unmarshal(f.objects[".cargoship/global.json"], &gd))
	assert.Equal(t, map[string]CarriedTotals{"q": want["q"], "": want[""]}, gd.Carried)

	got, _, err := newTestS3Store(f).Load()
	require.NoError(t, err)
	assert.Equal(t, want, got.Carried)
}

// TestS3Store_CarriedInTwoObjectsCountsOnce: an interrupted budget set or
// remove leaves a project's carried totals in both global.json and its object.
// They are two versions of one total, so Load keeps the newer, in either
// order, and never adds them.
func TestS3Store_CarriedInTwoObjectsCountsOnce(t *testing.T) {
	older := CarriedTotals{Records: 3, Cost: 3, First: time.Unix(1, 0).UTC(), Last: time.Unix(3, 0).UTC()}
	newer := CarriedTotals{Records: 5, Cost: 5, First: time.Unix(1, 0).UTC(), Last: time.Unix(5, 0).UTC()}
	for _, tc := range []struct {
		name            string
		global, project CarriedTotals
	}{
		{"object is newer", older, newer},
		{"global is newer", newer, older},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeS3()
			seedObject(f, ".cargoship/global.json", globalDoc{Version: StoreVersion, Carried: map[string]CarriedTotals{"p": tc.global}})
			project := tc.project
			seedObject(f, ".cargoship/projects/p.json", projectDoc{
				Version: StoreVersion,
				Budget:  config.ProjectBudget{ProjectID: "p", MaxBudget: 10},
				Carried: &project,
			})
			got, _, err := newTestS3Store(f).Load()
			require.NoError(t, err)
			assert.Equal(t, map[string]CarriedTotals{"p": newer}, got.Carried)
		})
	}
}

// preCarriedStore is a budget store as written before #1275: version 1 with no
// "carried" key.
const preCarriedStore = `{
  "version": 1,
  "project_budgets": {
    "p": {"project_id": "p", "max_budget": 10, "max_volume_gb": 0, "alert_threshold": 0.8, "volume_alert_threshold": 0.75}
  },
  "records": [
    {"timestamp": "2026-10-01T12:00:00Z", "operation": "upload", "service": "s3", "region": "us-east-1", "size_bytes": 0, "size_gb": 2, "cost": 1.25, "original_cost": 0, "discount_applied": 0, "currency": "USD", "job_id": "j1", "project_id": "p"},
    {"timestamp": "2026-10-02T12:00:00Z", "operation": "upload", "service": "s3", "region": "us-east-1", "size_bytes": 0, "size_gb": 1, "cost": 0.5, "original_cost": 0, "discount_applied": 0, "currency": "USD", "job_id": "j2"}
  ]
}`

// TestLedgerStore_PreCarriedStoreLoadsUnchanged: a store written before #1275
// loads with no carried totals and the same totals as before, and a save that
// trims nothing writes no "carried" key.
func TestLedgerStore_PreCarriedStoreLoadsUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budgets.json")
	t.Setenv(budgetStoreEnvOverride, path)
	require.NoError(t, os.WriteFile(path, []byte(preCarriedStore), 0600))

	got, _, err := localStore{}.Load()
	require.NoError(t, err)
	assert.Nil(t, got.Carried)
	require.Len(t, got.Records, 2)

	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	assert.InDelta(t, 1.25, m.GetReporter().GetProjectCosts("p"), 1e-9)
	assert.InDelta(t, 1.75, m.totalSpend(), 1e-9)
	assert.InDelta(t, 3.0, m.totalVolumeGB(), 1e-9)
	st, err := m.GetProjectBudgetStatus("p")
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC).Local().Format("2006-01-02"), st.PeriodStart)

	require.NoError(t, m.SetProjectBudget("p", 20, 0, 0.8, 0.75))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), `"carried"`)
}

func TestCarriedTotals_Overlaps(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 5, d, 12, 0, 0, 0, time.UTC) }
	c := CarriedTotals{Records: 3, First: day(10), Last: day(20)}
	cases := []struct {
		name       string
		c          CarriedTotals
		start, end time.Time
		want       bool
	}{
		{"window after the carried records", c, day(21), day(30), false},
		{"window before the carried records", c, day(1), day(10), false},
		{"window holds them all", c, day(1), day(25), true},
		{"window starts inside them", c, day(15), day(30), true},
		{"window ends inside them", c, day(1), day(15), true},
		{"open window starting inside them", c, day(20), time.Time{}, true},
		{"open window starting after them", c, day(21), time.Time{}, false},
		{"nothing carried", CarriedTotals{}, day(1), time.Time{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.c.overlaps(tc.start, tc.end))
		})
	}
}

// TestCostReporter_CarriedInWindowedSums: the windowed sums (the legacy monthly
// budget and budget-period volume) count carried totals that overlap the
// window, whole, and leave out those wholly before it.
func TestCostReporter_CarriedInWindowedSums(t *testing.T) {
	now := time.Now()
	r := NewCostReporter(&config.CostReportingConfig{}, nil, nil, nil)
	r.RecordCost(CostRecord{ProjectID: "p", Cost: 1, SizeGB: 1, Timestamp: now})
	old := CarriedTotals{Records: 2, Cost: 10, SizeGB: 10, First: now.AddDate(0, 0, -90), Last: now.AddDate(0, 0, -60)}
	r.SeedCarried(map[string]CarriedTotals{"p": old})
	assert.InDelta(t, 1.0, r.GetCurrentMonthCosts(), 1e-9, "carried totals wholly before this month are not this month's")
	assert.InDelta(t, 1.0, r.GetCurrentPeriodVolume(now.AddDate(0, 0, -30), now.AddDate(0, 0, 1)), 1e-9)
	assert.InDelta(t, 11.0, r.GetCurrentPeriodVolume(now.AddDate(0, 0, -70), now.AddDate(0, 0, 1)), 1e-9)

	recent := old
	recent.Last = now
	r.SeedCarried(map[string]CarriedTotals{"p": recent})
	assert.InDelta(t, 11.0, r.GetCurrentMonthCosts(), 1e-9, "carried totals reaching into this month count whole")
	assert.InDelta(t, 11.0, r.GetProjectCosts("p"), 1e-9)
	assert.InDelta(t, 11.0, r.TotalCosts(), 1e-9)
	assert.InDelta(t, 11.0, r.TotalVolumeGB(), 1e-9)
}

// TestComplianceReport_CountsCarried: a grant report's totals and period
// include the records the ledger cap trimmed.
func TestComplianceReport_CountsCarried(t *testing.T) {
	first := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	r := NewCostReporter(&config.CostReportingConfig{}, nil, nil, nil)
	r.SeedCarried(map[string]CarriedTotals{"grant": {Records: 40, Cost: 400, SizeGB: 80, First: first, Last: first.AddDate(0, 1, 0)}})

	only, err := r.GenerateNSFComplianceReport("grant", "NSF-1")
	require.NoError(t, err, "a project whose records were all trimmed still has a report")
	assert.Equal(t, int64(40), only.TotalFiles)
	assert.True(t, only.PeriodStart.Equal(first))

	r.RecordCost(CostRecord{ProjectID: "grant", Cost: 1, SizeGB: 2, Currency: "USD", Timestamp: first.AddDate(0, 3, 0)})
	rep, err := r.GenerateNSFComplianceReport("grant", "NSF-1")
	require.NoError(t, err)
	assert.Equal(t, int64(41), rep.TotalFiles)
	assert.InDelta(t, 401.0, rep.TotalCost, 1e-9)
	assert.InDelta(t, 82.0, rep.TotalSizeGB, 1e-9)
	assert.True(t, rep.PeriodStart.Equal(first), "the period starts at the first trimmed record")
	assert.True(t, rep.PeriodEnd.Equal(first.AddDate(0, 3, 0)))

	sum, err := r.GetProjectSummary("grant")
	require.NoError(t, err)
	assert.Equal(t, 41, sum.TotalFiles)
	assert.InDelta(t, 401.0/82.0, sum.AverageCostPerGB, 1e-9)
	assert.True(t, sum.FirstUpload.Equal(first))
	assert.True(t, sum.LastUpload.Equal(first.AddDate(0, 3, 0)))
}
