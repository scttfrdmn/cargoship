package cost

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestLegacyMonthlyBudget_ZeroThresholdSendsNoAlertAfterRecording pins round
// 6 of the #1609 review, item f: the check after recording spend tested the
// legacy monthly budget with budgetUsed > AlertThreshold, so a threshold of 0
// warned on any spend, while every other path read 0 as no threshold alert
// (alertsPast). #1686 replaced that check with CheckBudgetAlerts, whose
// legacy status uses alertsPast (getLegacyBudgetStatus).
func TestLegacyMonthlyBudget_ZeroThresholdSendsNoAlertAfterRecording(t *testing.T) {
	for _, c := range []struct {
		threshold float64
		alerts    bool
	}{
		{0, false},  // no threshold alert
		{0.4, true}, // at 50%, past it
	} {
		isolateBudgetStore(t)
		var logs bytes.Buffer
		m, err := NewManager(&config.CostControlConfig{MaxMonthlyBudget: 10, AlertThreshold: c.threshold},
			aws.Config{}, slog.New(slog.NewTextHandler(&logs, nil)))
		require.NoError(t, err)
		m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", Cost: 5, Timestamp: time.Now()})
		logs.Reset() // NewManager's warning about a monthly budget without a threshold

		require.NoError(t, m.RecordCompletedUpload(context.Background(), "f", 1<<20, 1,
			config.StorageClassStandard, "us-east-1", "j", "", nil))
		assert.Equal(t, c.alerts, strings.Contains(strings.ToLower(logs.String()), "budget alert"),
			"threshold %v at 50%%: %s", c.threshold, logs.String())
	}
}

// opRecord is one record of operation op, in project p.
func opRecord(op string, at time.Time) CostRecord {
	return CostRecord{Operation: "upload", Service: "s3", ProjectID: "p", OperationID: op, JobID: op, FileName: op,
		Timestamp: at, Cost: 1, SizeGB: 1}
}

// TestTrimLedger_AnOperationIntoThisSaveKeepsTheStoredDetail pins round 6,
// item g: when one operation had records both in the store and in this save,
// the cut moved past this save's records, and min(trim, persisted) then folded
// every stored record, so reports lost all their detail. One record over the
// cap is enough.
func TestTrimLedger_AnOperationIntoThisSaveKeepsTheStoredDetail(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	fresh := LedgerState{Records: []CostRecord{
		opRecord("x", t0), opRecord("a", t0.Add(time.Hour)), opRecord("b", t0.Add(2*time.Hour)), opRecord("c", t0.Add(3*time.Hour)),
	}}
	x2 := opRecord("x", t0.Add(4*time.Hour)) // x's other storage class, in this save
	d := ledgerDelta{addedRecords: []CostRecord{x2}, baseRecords: map[string]int{recordKey(x2): 0}, maxRecords: 4}

	out := d.applyTo(fresh)
	assert.Len(t, out.Records, 5, "the cut stops before x: no stored record is folded")
	assert.Empty(t, out.Carried, "nothing carried forward")
}

// TestTrimLedger_TheCutStopsBeforeAnOperationIntoThisSave: the cut folds what
// it can before that operation, even when that is less than the cap asks for.
func TestTrimLedger_TheCutStopsBeforeAnOperationIntoThisSave(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	stored := func() []CostRecord {
		return []CostRecord{
			opRecord("a", t0), opRecord("b", t0.Add(time.Hour)), opRecord("x", t0.Add(2*time.Hour)), opRecord("c", t0.Add(3*time.Hour)),
		}
	}
	x2 := opRecord("x", t0.Add(4*time.Hour))

	// At cap+1, the oldest record goes, as without x.
	kept, carried := trimLedger(append(stored(), x2), 4, 4, nil)
	assert.Len(t, kept, 4)
	assert.Equal(t, 1, carried["p"].Records, "a is folded")

	// At cap+3, a and b go, and the ledger stays over the cap until the next
	// save, which has all of x's records.
	kept, carried = trimLedger(append(stored(), x2), 4, 2, nil)
	assert.Len(t, kept, 3, "x, c and x's other record are kept")
	assert.Equal(t, 2, carried["p"].Records, "a and b are folded")
}

// TestS3Store_RefusesAnObjectHoldingAnotherProjectsBudget pins round 6, item
// h: a project object whose budget names another project was filed under the
// object's key without a word. That enforced the budget on the key's project,
// left the other project without one, and the next Save moved the records in
// it that the other project recorded to global.json. It is refused now, as an
// unparseable object is: the error names both projects and the object, the
// local copy isn't served, and nothing is written.
func TestS3Store_RefusesAnObjectHoldingAnotherProjectsBudget(t *testing.T) {
	isolateBudgetStore(t)
	f := newFakeS3()
	seedObject(f, ".cargoship/global.json", globalDoc{Version: StoreVersion, ProjectObjects: []string{"a"}})
	seedObject(f, ".cargoship/projects/a.json", projectDoc{Version: StoreVersion,
		Budget:  config.ProjectBudget{ProjectID: "b", MaxBudget: 10},
		Records: []CostRecord{{Operation: "upload", ProjectID: "b", JobID: "j", Cost: 3, Timestamp: time.Unix(5, 0).UTC()}}})
	mirror := &localStore{}
	require.NoError(t, mirror.Save(LedgerState{ProjectBudgets: map[string]config.ProjectBudget{"a": {ProjectID: "a", MaxBudget: 99}}}, ""))
	s := newS3Store(context.Background(), f, "test-bucket", ".cargoship/", mirror)
	waits := 0
	s.wait = func(int) { waits++ }

	_, _, err := s.Load()
	require.ErrorIs(t, err, ErrBudgetStoreCorrupt, "not served from the local copy")
	assert.Contains(t, err.Error(), "s3://test-bucket/.cargoship/projects/a.json")
	assert.Contains(t, err.Error(), `"a"`)
	assert.Contains(t, err.Error(), `"b"`)
	assert.Zero(t, waits, "refused at once, not read again")

	d := diffLedger(fingerprintLedger(LedgerState{}), LedgerState{
		ProjectBudgets: map[string]config.ProjectBudget{"q": {ProjectID: "q", MaxBudget: 1}},
	})
	require.ErrorIs(t, saveMerged(s, d, noWait), ErrBudgetStoreCorrupt)
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Zero(t, f.puts, "nothing is written over it")
	assert.NotContains(t, f.objects, ".cargoship/projects/b.json")
}

// TestS3Store_AnObjectWithoutAnInsideIDIsItsKeys: an object whose budget names
// no project is the key's project's, as before.
func TestS3Store_AnObjectWithoutAnInsideIDIsItsKeys(t *testing.T) {
	f := newFakeS3()
	seedObject(f, ".cargoship/global.json", globalDoc{Version: StoreVersion, ProjectObjects: []string{"a"}})
	seedObject(f, ".cargoship/projects/a.json", projectDoc{Version: StoreVersion, Budget: config.ProjectBudget{MaxBudget: 10}})
	state, _, err := newTestS3Store(f).Load()
	require.NoError(t, err)
	assert.Equal(t, 10.0, state.ProjectBudgets["a"].MaxBudget)
}

// TestS3Store_AGateReadAfterALostSaveReadsInFull pins round 6, item i: a Load
// within 2s of a lost conditional write read once, as saveMerged's retry
// does, whoever made it. A budget gate's Reload then met a move halfway and
// failed, where a full Load reads again and counts it. Only saveMerged's own
// re-read reads once now.
func TestS3Store_AGateReadAfterALostSaveReadsInFull(t *testing.T) {
	f := newFakeS3()
	seedObject(f, ".cargoship/global.json", globalDoc{Version: StoreVersion, ProjectObjects: []string{"p"}})
	seedObject(f, ".cargoship/projects/p.json", projectDoc{Version: StoreVersion,
		Budget: config.ProjectBudget{ProjectID: "p", MaxBudget: 10}})
	f.alwaysFail412[".cargoship/global.json"] = true
	s := newS3Store(context.Background(), &moveAfterConflictS3{fakeS3: f}, "test-bucket", ".cargoship/", nil)
	s.wait = noWait

	state, tok, err := s.Load()
	require.NoError(t, err)
	state.GlobalBudget = &config.GlobalBudget{MaxBudget: 5}
	require.ErrorIs(t, s.Save(state, tok), ErrBudgetStoreConflict, "another writer got in first")

	// The next listing hides p's object, as a `budget set` under way would.
	state, _, err = s.Load()
	require.NoError(t, err, "a gate's read retries a move")
	assert.Contains(t, state.ProjectBudgets, "p")
}

// TestSaveMerged_ReadsOnceThroughTheManagersWrapper: saveState wraps the store
// (savingStore), and the wrapper passes saveMerged's re-read on.
func TestSaveMerged_ReadsOnceThroughTheManagersWrapper(t *testing.T) {
	f := newFakeS3()
	seedObject(f, ".cargoship/global.json", globalDoc{Version: StoreVersion, ProjectObjects: []string{"p"}})
	seedObject(f, ".cargoship/projects/p.json", projectDoc{Version: StoreVersion,
		Budget: config.ProjectBudget{ProjectID: "p", MaxBudget: 10}})
	f.alwaysFail412[".cargoship/global.json"] = true
	s := newS3Store(context.Background(), &moveAfterConflictS3{fakeS3: f}, "test-bucket", ".cargoship/", nil)
	innerWaits := 0
	s.wait = func(int) { innerWaits++ }

	r := CostRecord{Operation: "upload", Cost: 1, Timestamp: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	d := ledgerDelta{addedRecords: []CostRecord{r}, baseRecords: map[string]int{recordKey(r): 0}}
	var saved LedgerState
	c := newTestSaveClock(mergeSaveBudget) // past the bound at the first backoff: the fewest attempts (#3096)
	require.ErrorIs(t, saveMergedWithin(context.Background(), savingStore{BudgetStore: s, saved: &saved}, d, c.wait,
		newMergeSaveDeadline(c.now, nil)),
		ErrBudgetStoreConflict)
	assert.Zero(t, innerWaits, "no Load retries inside an attempt")
}

// TestBudgetAlert_ReportsTheThresholdItUsed pins round 6, item k: an alert's
// threshold_percent was MaxBudget*0.8, and volume_threshold_percent
// MaxVolumeGB*0.75: a dollar amount and a GB figure, at fixed fractions,
// whatever the budget's thresholds were. They are the thresholds the status
// used, as percents.
func TestBudgetAlert_ReportsTheThresholdItUsed(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(&config.CostControlConfig{}, aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.SetProjectBudget("p", 1000, 200, 0.5, 0.6))
	require.NoError(t, m.SetGlobalBudget(1000, 200, 0.5, 0.6))
	m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", ProjectID: "p", Cost: 550, SizeGB: 130, Timestamp: time.Now()})

	for _, project := range []string{"p", ""} {
		alerts, err := m.CheckBudgetAlerts(context.Background(), project)
		require.NoError(t, err)
		got := map[BudgetAlertType]*BudgetAlert{}
		for _, a := range alerts {
			got[a.Type] = a
		}
		require.Contains(t, got, AlertTypeCostThreshold, "project %q", project)
		require.Contains(t, got, AlertTypeVolumeThreshold, "project %q", project)
		assert.InDelta(t, 50, got[AlertTypeCostThreshold].ThresholdPercent, 1e-9, "project %q: the cost threshold, 0.5", project)
		assert.InDelta(t, 60, got[AlertTypeVolumeThreshold].VolumeThresholdPercent, 1e-9, "project %q: the volume threshold, 0.6", project)
	}

	// The over-budget alert reports the threshold too.
	a := costAlertFor("p", "Project p", &BudgetStatus{MaxBudget: 10, OverBudget: true, AlertThreshold: 0.9})
	require.NotNil(t, a)
	assert.InDelta(t, 90, a.ThresholdPercent, 1e-9)
}

// TestBudgetAlert_ReportsAPeriodsThreshold: a project's cost threshold of 0
// takes a budget period's (projectBudgetStatusAt), and its alert reports that
// one.
func TestBudgetAlert_ReportsAPeriodsThreshold(t *testing.T) {
	isolateBudgetStore(t)
	now := time.Now()
	m, err := NewManager(&config.CostControlConfig{ProjectBudgets: map[string]config.ProjectBudget{
		"p": {ProjectID: "p", MaxBudget: 1000, BudgetPeriod: &config.BudgetPeriod{
			Type: config.BudgetPeriodMonthly, MaxBudget: 1000, AlertThreshold: 0.25, StartDate: &now}},
	}}, aws.Config{}, nil)
	require.NoError(t, err)
	m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", ProjectID: "p", Cost: 300, Timestamp: now})

	a, err := m.CheckBudgetStatus(context.Background(), "p")
	require.NoError(t, err)
	require.NotNil(t, a)
	assert.Equal(t, AlertTypeCostThreshold, a.Type)
	assert.InDelta(t, 25, a.ThresholdPercent, 1e-9)
}
