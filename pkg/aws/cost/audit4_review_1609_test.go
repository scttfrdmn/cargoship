package cost

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// perClassUpload is the records of one --auto-tier upload of job in classes
// storage classes, a nanosecond apart, as RecordArchivalCosts writes them.
func perClassUpload(job string, at time.Time, classes int) []CostRecord {
	out := make([]CostRecord, 0, classes)
	for i := range classes {
		out = append(out, CostRecord{Operation: "upload", Service: "s3", ProjectID: "p", JobID: job, FileName: job,
			Timestamp: at.Add(time.Duration(i)), Cost: 1, SizeGB: 1})
	}
	return out
}

// TestCarried_CountsOperationsNotRecords pins the #1609 review's point 4: the
// ledger cap folds the oldest records into carried totals, which counted
// records. A trimmed --auto-tier upload then counted once per class in
// TotalFiles (`cost project`, the compliance report), and an upload whose
// records the cut split counted on both sides of it.
func TestCarried_CountsOperationsNotRecords(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	var records []CostRecord
	records = append(records, perClassUpload("u1", t0, 3)...)
	records = append(records, perClassUpload("u2", t0.Add(time.Hour), 3)...)
	records = append(records, perClassUpload("u3", t0.Add(2*time.Hour), 3)...)

	// A cap of 5 cuts after 4 records: all of u1 and one of u2's three.
	kept, carried := trimLedger(append([]CostRecord(nil), records...), len(records), 5, nil)

	cr := NewCostReporter(&config.CostReportingConfig{}, nil, nil, nil)
	cr.SeedRecords(kept)
	cr.SeedCarried(carried)
	s, err := cr.GetProjectSummary("p")
	require.NoError(t, err)
	assert.Equal(t, 3, s.TotalFiles, "three uploads, trimmed or not")
	assert.InDelta(t, 9.0, s.TotalCost, 1e-9, "the trim keeps every record's cost")

	c, err := cr.GenerateNSFComplianceReport("p", "G-1")
	require.NoError(t, err)
	assert.Equal(t, int64(3), c.TotalFiles, "three uploads in the compliance report too")
}

// TestCarried_ALedgerTrimmedBeforeOperationsWereCounted: carried totals written
// before #1609 hold no operation count. Each of their records counts as one
// operation, as it did, and operations folded later add to that.
func TestCarried_ALedgerTrimmedBeforeOperationsWereCounted(t *testing.T) {
	var old map[string]CarriedTotals
	require.NoError(t, json.Unmarshal([]byte(`{"p":{"records":4,"cost":4,"size_gb":4,"first":"2026-10-01T00:00:00Z","last":"2026-10-02T00:00:00Z"}}`), &old))
	b, err := json.Marshal(old)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "operations", "an old ledger is written back as it was read")

	cr := NewCostReporter(&config.CostReportingConfig{}, nil, nil, nil)
	cr.SeedCarried(old)
	s, err := cr.GetProjectSummary("p")
	require.NoError(t, err)
	assert.Equal(t, 4, s.TotalFiles, "an old carried record counts as one operation")

	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	recs := append(perClassUpload("u1", t0, 3), perClassUpload("u2", t0.Add(time.Hour), 3)...)
	kept, carried := trimLedger(recs, len(recs), 3, cloneCarried(old))
	cr = NewCostReporter(&config.CostReportingConfig{}, nil, nil, nil)
	cr.SeedRecords(kept)
	cr.SeedCarried(carried)
	s, err = cr.GetProjectSummary("p")
	require.NoError(t, err)
	assert.Equal(t, 6, s.TotalFiles, "4 old records and 2 uploads")
}

// abaS3 runs before just before the first read of key, and after just after
// it: a `budget set` landing before a Load reads global.json and a `budget
// remove` after, so that the objects' names are the same before and after.
type abaS3 struct {
	*fakeS3
	key           string
	before, after func()
	done          bool
}

func (s *abaS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	first := !s.done && aws.ToString(in.Key) == s.key
	if first {
		s.done = true
		s.before()
	}
	out, err := s.fakeS3.GetObject(ctx, in, opts...)
	if first {
		s.after()
	}
	return out, err
}

// TestS3Store_LoadDuringASetThenRemove pins the #1609 review's point 5: Load
// compared only the objects' names before and after its reads. `budget set p`
// moved p's records into p.json, the Load read global.json without them, and
// `budget remove p` moved them back and deleted p.json before the Load listed
// again. The names matched, and the Load missed p's spend, so a budget gate
// could let through an upload it should refuse.
func TestS3Store_LoadDuringASetThenRemove(t *testing.T) {
	r := CostRecord{Timestamp: time.Unix(5, 0).UTC(), ProjectID: "p", JobID: "j", FileName: "f", Cost: 3, SizeGB: 1}
	globalKey := ".cargoship/global.json"
	f := newFakeS3()
	seedObject(f, globalKey, globalDoc{Version: StoreVersion, Records: []CostRecord{r}})
	writer := newTestS3Store(f)
	move := func(set bool) {
		state, tok, err := writer.Load()
		require.NoError(t, err)
		if set {
			state.ProjectBudgets["p"] = config.ProjectBudget{ProjectID: "p", MaxBudget: 10}
		} else {
			delete(state.ProjectBudgets, "p")
		}
		require.NoError(t, writer.Save(state, tok))
	}

	reader := newS3Store(context.Background(), &abaS3{fakeS3: f, key: globalKey,
		before: func() { move(true) }, after: func() { move(false) }}, "test-bucket", ".cargoship/", nil)
	reader.wait = func(int) {}
	got, _, err := reader.Load()
	require.NoError(t, err)
	require.NotContains(t, f.objects, ".cargoship/projects/p.json", "the budget was set and removed")
	assert.Len(t, got.Records, 1, "p's record is counted")
}

// TestS3Store_LoadBacksOffBetweenReads pins the #1609 review's point 6: Load's
// retries ran back to back.
func TestS3Store_LoadBacksOffBetweenReads(t *testing.T) {
	f := newFakeS3()
	seedObject(f, ".cargoship/global.json", globalDoc{Version: StoreVersion})
	s := newS3Store(context.Background(), &churningS3{fakeS3: f}, "test-bucket", ".cargoship/", nil)
	var waits []int
	s.wait = func(attempt int) { waits = append(waits, attempt) }
	_, _, err := s.Load()
	require.ErrorIs(t, err, ErrBudgetStoreConflict)
	assert.Equal(t, []int{1, 2, 3, 4}, waits, "a wait between reads, none after the last")
}

// conflictingLoads is a BudgetStore whose first n Loads fail with
// ErrBudgetStoreConflict, as an S3 store's does when writers keep moving its
// objects while it reads them.
type conflictingLoads struct {
	BudgetStore
	n int
}

func (s *conflictingLoads) Load() (LedgerState, Token, error) {
	if s.n > 0 {
		s.n--
		return LedgerState{}, "", errors.Join(ErrBudgetStoreConflict, errStoreMoved)
	}
	return s.BudgetStore.Load()
}

// TestSaveMerged_RetriesALoadConflict pins the #1609 review's point 6:
// saveMerged retried a Save's conflict but gave up on a Load's.
func TestSaveMerged_RetriesALoadConflict(t *testing.T) {
	f := newFakeS3()
	s := &conflictingLoads{BudgetStore: newTestS3Store(f), n: 2}
	d := diffLedger(fingerprintLedger(LedgerState{}), LedgerState{
		ProjectBudgets: map[string]config.ProjectBudget{"p": {ProjectID: "p", MaxBudget: 10}},
	})
	require.NoError(t, saveMerged(s, d, noWait), "a Load that met a moving store is retried")
	got, _, err := newTestS3Store(f).Load()
	require.NoError(t, err)
	assert.Equal(t, 10.0, got.ProjectBudgets["p"].MaxBudget)
}

// TestAlertThreshold_ZeroIsNoThresholdAlert pins the #1609 review's point 7: a
// threshold of 0 meant "never alert" for the global ceiling but "alert on any
// usage" for a project's cost and volume and the budget periods. 0 is no
// threshold alert everywhere; being over the limit still is.
func TestAlertThreshold_ZeroIsNoThresholdAlert(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(&config.CostControlConfig{}, aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.SetProjectBudget("p", 10, 10, 0, 0))
	require.NoError(t, m.SetGlobalBudget(10, 10, 0, 0))
	m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", ProjectID: "p", Cost: 5, SizeGB: 5, Timestamp: time.Now()})

	project, err := m.GetProjectBudgetStatus("p")
	require.NoError(t, err)
	assert.False(t, project.AlertTriggered, "project cost at 50%, threshold 0")
	assert.False(t, project.VolumeAlertTriggered, "project volume at 50%, threshold 0")
	global := m.GetGlobalTeamBudgetStatus()
	assert.False(t, global.AlertTriggered || global.VolumeAlertTriggered, "global at 50%, threshold 0")

	now := time.Now()
	period, err := NewManager(&config.CostControlConfig{BudgetPeriods: []config.BudgetPeriod{{
		Type: config.BudgetPeriodMonthly, MaxBudget: 10, StartDate: &now,
	}}}, aws.Config{}, nil)
	require.NoError(t, err)
	period.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", Cost: 5, Timestamp: time.Now()})
	assert.False(t, period.GetGlobalBudgetStatus().AlertTriggered, "a budget period at 50%, threshold 0")

	legacy, err := NewManager(&config.CostControlConfig{MaxMonthlyBudget: 10}, aws.Config{}, nil)
	require.NoError(t, err)
	legacy.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", Cost: 5, Timestamp: time.Now()})
	assert.False(t, legacy.GetGlobalBudgetStatus().AlertTriggered, "the legacy monthly budget at 50%, threshold 0")

	m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", ProjectID: "p", Cost: 10, SizeGB: 10, Timestamp: time.Now()})
	alerts, err := m.CheckBudgetStatus(context.Background(), "p")
	require.NoError(t, err)
	require.NotNil(t, alerts, "over the limit still alerts")
	assert.Equal(t, SeverityCritical, alerts.Severity)
}

// TestNewManager_RefusesAConfigBudgetThatIsNotFinite pins the #1609 review's
// point 8: budgets from the config file skipped validateBudgetLimits, so a
// YAML .inf or .nan reached the store, and every later save failed to encode.
func TestNewManager_RefusesAConfigBudgetThatIsNotFinite(t *testing.T) {
	for name, cfg := range map[string]*config.CostControlConfig{
		"project .inf": {ProjectBudgets: map[string]config.ProjectBudget{"p": {ProjectID: "p", MaxBudget: math.Inf(1)}}},
		"project .nan": {ProjectBudgets: map[string]config.ProjectBudget{"p": {ProjectID: "p", MaxBudget: 10, AlertThreshold: math.NaN()}}},
		"global .inf":  {GlobalBudget: &config.GlobalBudget{MaxVolumeGB: math.Inf(1)}},
		"global 80":    {GlobalBudget: &config.GlobalBudget{MaxBudget: 10, AlertThreshold: 80}},
	} {
		t.Run(name, func(t *testing.T) {
			isolateBudgetStore(t)
			_, err := NewManager(cfg, aws.Config{}, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "cost_control.")
		})
	}
}

// TestBudgetLimits_ANaNThresholdIsAFraction pins the #1609 review's point 9:
// a NaN threshold was told "use 0 for unlimited", which a threshold isn't.
func TestBudgetLimits_ANaNThresholdIsAFraction(t *testing.T) {
	for _, v := range []float64{math.NaN(), math.Inf(1)} {
		err := validateBudgetLimits(10, 0, v, 0.75)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "fraction from 0.0 to 1.0")
		assert.NotContains(t, err.Error(), "unlimited")

		err = validateBudgetLimits(10, 0, 0.8, v)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "volume alert threshold must be a fraction from 0.0 to 1.0")
	}
}
