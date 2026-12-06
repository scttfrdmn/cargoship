package cost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// churnFirstReads adds a project object before each of the first reads of
// global.json, as a store that writers keep changing for a while.
type churnFirstReads struct {
	*fakeS3
	reads int
	n     int
}

func (s *churnFirstReads) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if aws.ToString(in.Key) == ".cargoship/global.json" && s.reads > 0 {
		s.reads--
		s.n++
		seedObject(s.fakeS3, fmt.Sprintf(".cargoship/projects/churn%d.json", s.n),
			projectDoc{Version: StoreVersion, Budget: config.ProjectBudget{ProjectID: fmt.Sprintf("churn%d", s.n)}})
	}
	return s.fakeS3.GetObject(ctx, in, opts...)
}

// TestS3Store_ALoadConflictIsNotServedFromTheMirror pins the #1609 review's
// second round, point 1: Load served the local mirror, with no error, for any
// failure that wasn't a corrupt object, so a read that kept meeting other
// writers' changes read the stale local copy. Every production S3 store has a
// mirror, so the under-count the conflict check is there to stop came back.
func TestS3Store_ALoadConflictIsNotServedFromTheMirror(t *testing.T) {
	isolateBudgetStore(t)
	cached := LedgerState{Version: StoreVersion, ProjectBudgets: map[string]config.ProjectBudget{"p": {ProjectID: "p", MaxBudget: 7}}}
	require.NoError(t, (&localStore{}).Save(cached, ""))

	f := newFakeS3()
	seedObject(f, ".cargoship/global.json", globalDoc{Version: StoreVersion})
	s := newS3Store(context.Background(), &churningS3{fakeS3: f}, "test-bucket", ".cargoship/", &localStore{})
	s.wait = noWait
	_, tok, err := s.Load()
	require.ErrorIs(t, err, ErrBudgetStoreConflict, "a store that kept changing isn't read from the local copy")
	assert.Empty(t, tok)
}

// TestSaveMerged_AConflictedLoadDoesNotWriteTheMirrorBack: saveMerged applied
// its change to the mirror a conflicted Load served, and wrote it. A budget
// the mirror still held, removed from S3 since, was written back to S3.
func TestSaveMerged_AConflictedLoadDoesNotWriteTheMirrorBack(t *testing.T) {
	isolateBudgetStore(t)
	stale := LedgerState{Version: StoreVersion, ProjectBudgets: map[string]config.ProjectBudget{"removed": {ProjectID: "removed", MaxBudget: 1}}}
	require.NoError(t, (&localStore{}).Save(stale, ""))

	f := newFakeS3()
	seedObject(f, ".cargoship/global.json", globalDoc{Version: StoreVersion})
	s := newS3Store(context.Background(), &churnFirstReads{fakeS3: f, reads: loadAttempts}, "test-bucket", ".cargoship/", &localStore{})
	s.wait = noWait

	d := diffLedger(fingerprintLedger(LedgerState{}), LedgerState{
		ProjectBudgets: map[string]config.ProjectBudget{"p": {ProjectID: "p", MaxBudget: 10}},
	})
	require.NoError(t, saveMerged(s, d, noWait))
	_, resurrected := f.objects[".cargoship/projects/removed.json"]
	assert.False(t, resurrected, "the stale local copy's budget is not written to S3")
	_, saved := f.objects[".cargoship/projects/p.json"]
	assert.True(t, saved)
}

// TestSameETag pins the review's point 3: S3 quotes ETags, and some
// S3-compatible stores and proxies don't, or change the hex digits' case. A
// read compared them as strings.
func TestSameETag(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{`"abc123"`, `"abc123"`, true},
		{`"abc123"`, `abc123`, true},
		{`"ABC123"`, `abc123`, true},
		{`"abc123-2"`, `"abc123-2"`, true},
		{`"abc123"`, `"abc124"`, false},
		{``, `"abc123"`, false},
	} {
		assert.Equal(t, c.want, sameETag(c.a, c.b), "%s vs %s", c.a, c.b)
	}
}

// appendingS3 has another writer append a record before every read of key.
type appendingS3 struct {
	*fakeS3
	keys   map[string]func()
	writes int
}

func (s *appendingS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if write, ok := s.keys[aws.ToString(in.Key)]; ok {
		s.writes++
		write()
	}
	return s.fakeS3.GetObject(ctx, in, opts...)
}

// appendRecord saves one record for project through a store of its own, as
// another upload's writer does.
func appendRecord(t *testing.T, f *fakeS3, project string, n int) {
	t.Helper()
	r := CostRecord{Timestamp: time.Unix(int64(1000+n), 0).UTC(), ProjectID: project,
		JobID: fmt.Sprintf("%s-%d", project, n), FileName: "f", Cost: 1, SizeGB: 1}
	d := diffLedger(fingerprintLedger(LedgerState{}), LedgerState{Records: []CostRecord{r}})
	require.NoError(t, saveMerged(newTestS3Store(f), d, noWait))
}

// seedBudgetedStore writes a store with a budget for p and a record each for p
// and for q, which has no budget (so its records are in global.json), through
// the store's own Save.
func seedBudgetedStore(t *testing.T, f *fakeS3) {
	t.Helper()
	d := diffLedger(fingerprintLedger(LedgerState{}), LedgerState{
		ProjectBudgets: map[string]config.ProjectBudget{"p": {ProjectID: "p", MaxBudget: 100}},
		Records: []CostRecord{
			{Timestamp: time.Unix(1, 0).UTC(), ProjectID: "p", JobID: "p0", FileName: "f", Cost: 1, SizeGB: 1},
			{Timestamp: time.Unix(2, 0).UTC(), ProjectID: "q", JobID: "q0", FileName: "f", Cost: 1, SizeGB: 1},
		},
	})
	require.NoError(t, saveMerged(newTestS3Store(f), d, noWait))
}

// TestS3Store_RecordAppendsDuringALoadAreNotAMove pins the #1609 review's
// second round, point 2: every read compared each object's ETag with the
// listing's, so a record another upload appended to global.json or a project's
// object between the listing and the read was taken for a budget move. Under a
// fleet's steady writes every Load re-read the store five times and gave up.
// An append moves no record, so a read that meets one loses nothing.
func TestS3Store_RecordAppendsDuringALoadAreNotAMove(t *testing.T) {
	f := newFakeS3()
	seedBudgetedStore(t, f)
	n := 0
	appender := &appendingS3{fakeS3: f, keys: map[string]func(){
		".cargoship/global.json":     func() { n++; appendRecord(t, f, "q", n) },
		".cargoship/projects/p.json": func() { n++; appendRecord(t, f, "p", n) },
	}}
	reader := newS3Store(context.Background(), appender, "test-bucket", ".cargoship/", nil)
	waits := 0
	reader.wait = func(int) { waits++ }

	got, _, err := reader.Load()
	require.NoError(t, err)
	assert.Zero(t, waits, "one read: an append is not a move")
	assert.GreaterOrEqual(t, len(got.Records), 2, "the seeded records are read")
}

// TestS3Store_ConcurrentAppendersDontMakeLoadsRetry measures the point 2
// conflict rate: writers append records to their own projects' objects and to
// global.json while a reader loads the store over and over. No Load retries.
func TestS3Store_ConcurrentAppendersDontMakeLoadsRetry(t *testing.T) {
	const writers, appends = 4, 25
	f := newFakeS3()
	budgets := map[string]config.ProjectBudget{}
	for w := range writers {
		id := fmt.Sprintf("w%d", w)
		budgets[id] = config.ProjectBudget{ProjectID: id, MaxBudget: 1000}
	}
	require.NoError(t, saveMerged(newTestS3Store(f), diffLedger(fingerprintLedger(LedgerState{}),
		LedgerState{ProjectBudgets: budgets}), noWait))

	yield := func(int) { runtime.Gosched() }
	var wg sync.WaitGroup
	for w := range writers + 1 { // the last writer appends to global.json
		wg.Add(1)
		go func() {
			defer wg.Done()
			project := fmt.Sprintf("w%d", w)
			if w == writers {
				project = "unbudgeted"
			}
			for i := range appends {
				r := CostRecord{Timestamp: time.Unix(int64(w*1000+i), 0).UTC(), ProjectID: project,
					JobID: fmt.Sprintf("%s-%d", project, i), FileName: "f", Cost: 1, SizeGB: 1}
				d := diffLedger(fingerprintLedger(LedgerState{}), LedgerState{Records: []CostRecord{r}})
				assert.NoError(t, saveMerged(newTestS3Store(f), d, yield))
				runtime.Gosched()
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()

	loads, retries, failures := 0, 0, 0
	reader := newTestS3Store(f)
	reader.wait = func(int) { retries++ }
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		if _, _, err := reader.Load(); err != nil {
			failures++
		}
		loads++
	}
	t.Logf("%d writers x %d appends: %d loads, %d re-reads, %d failed loads", writers+1, appends, loads, retries, failures)
	assert.Zero(t, failures, "no Load gives up")
	assert.Zero(t, retries, "no Load re-reads the store")

	got, _, err := newTestS3Store(f).Load()
	require.NoError(t, err)
	assert.Len(t, got.Records, (writers+1)*appends, "every append landed")
}

// TestS3Store_AGlobalThatNamesAMissingObjectIsReadOnASecondLook: global.json
// names the projects that had objects of their own when it was written, so a
// read that finds one it didn't list knows a `budget set` moved records past
// it, and reads again. If the second read finds global.json unchanged and the
// object still missing, no move is under way: that object was deleted. The
// read stands as it is rather than failing every Load until someone repairs
// the store by hand (any budget change rewrites global.json and repairs it).
func TestS3Store_AGlobalThatNamesAMissingObjectIsReadOnASecondLook(t *testing.T) {
	f := newFakeS3()
	f.objects[".cargoship/global.json"] = []byte(`{"version":1,"project_objects":["gone"],"records":[` +
		`{"timestamp":"1970-01-01T00:00:01Z","operation":"upload","service":"s3","region":"","size_bytes":0,` +
		`"size_gb":1,"cost":1,"original_cost":1,"discount_applied":0,"currency":"USD","job_id":"j","project_id":"q"}]}`)
	f.etags[".cargoship/global.json"] = `"etag-g"`
	s := newTestS3Store(f)
	var waits []int
	s.wait = func(attempt int) { waits = append(waits, attempt) }
	got, _, err := s.Load()
	require.NoError(t, err)
	assert.Equal(t, []int{1}, waits, "read twice: once to find the gap, once to see it stays")
	assert.Len(t, got.Records, 1)
}

// recordsFromJSON decodes records written as the store writes them.
func recordsFromJSON(t *testing.T, s string) []CostRecord {
	t.Helper()
	var out []CostRecord
	require.NoError(t, json.Unmarshal([]byte(s), &out))
	return out
}

// TestOperationCount_TwoUploadsInOneClockTick pins the review's point 5: the
// records of one operation were told apart by time, so two uploads of one job
// and name recorded within a microsecond (a coarse clock's tick, on Windows)
// counted as one. Each RecordArchivalCosts call now names its operation.
func TestOperationCount_TwoUploadsInOneClockTick(t *testing.T) {
	recs := recordsFromJSON(t, `[
		{"timestamp":"2026-11-01T00:00:00Z","operation":"upload","job_id":"j","file_name":"f","project_id":"p","operation_id":"a"},
		{"timestamp":"2026-11-01T00:00:00Z","operation":"upload","job_id":"j","file_name":"f","project_id":"p","operation_id":"b"}]`)
	assert.Equal(t, 2, countOperations(recs), "two named operations")
}

// TestRecordArchivalCosts_NamesItsOperation: the records of one call share
// one operation ID, and the next call's records another.
func TestRecordArchivalCosts_NamesItsOperation(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(&config.CostControlConfig{}, aws.Config{}, nil)
	require.NoError(t, err)
	ctx := context.Background()
	const gb = int64(1 << 30)
	usage := []ClassUsage{
		{StorageClass: config.StorageClassStandard, SizeBytes: gb, Objects: 1},
		{StorageClass: config.StorageClassGlacierIR, SizeBytes: gb, Objects: 1},
	}
	require.NoError(t, m.GetReporter().RecordArchivalCosts(ctx, "f", usage, "us-east-1", "j", "p", nil))
	require.NoError(t, m.GetReporter().RecordArchivalCosts(ctx, "f", usage, "us-east-1", "j", "p", nil))

	b, err := json.Marshal(m.GetReporter().SnapshotRecords())
	require.NoError(t, err)
	var raw []map[string]any
	require.NoError(t, json.Unmarshal(b, &raw))
	require.Len(t, raw, 4)
	ids := []any{raw[0]["operation_id"], raw[1]["operation_id"], raw[2]["operation_id"], raw[3]["operation_id"]}
	require.NotEmpty(t, ids[0])
	assert.Equal(t, ids[0], ids[1], "one call, one operation")
	assert.Equal(t, ids[2], ids[3])
	assert.NotEqual(t, ids[0], ids[2], "two calls, two operations")
	assert.Equal(t, 2, countOperations(m.GetReporter().SnapshotRecords()))
}

// TestTrimLedger_TheCutAgreesWithTheCount pins the review's point 5 in the
// trim: it kept an operation together by comparing neighbours, while
// countOperations grouped by time alone. One upload's two records with another
// upload's record between them in time were split by the cut, and the upload
// counted on both sides of it.
func TestTrimLedger_TheCutAgreesWithTheCount(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	recs := []CostRecord{
		{Operation: "upload", JobID: "u1", FileName: "u1", ProjectID: "p", Timestamp: t0, Cost: 1},
		{Operation: "upload", JobID: "u2", FileName: "u2", ProjectID: "p", Timestamp: t0.Add(500 * time.Nanosecond), Cost: 1},
		{Operation: "upload", JobID: "u1", FileName: "u1", ProjectID: "p", Timestamp: t0.Add(900 * time.Nanosecond), Cost: 1},
	}
	require.Equal(t, 2, countOperations(recs))
	kept, carried := trimLedger(append([]CostRecord(nil), recs...), len(recs), 2, nil)
	assert.Equal(t, 2, carried["p"].operations()+countOperations(kept), "two uploads, trimmed or not")
}

// TestTrimLedger_AnOperationIntoThisSavesRecordsStillTrims pins the review's
// point 6: the cut moved back before an operation it would split, and when
// that operation reached into this save's own records it moved back to the
// start, so the ledger was never trimmed. Round 6: this save can't fold that
// operation whole, and folding every persisted record lost the stored
// ledger's detail, so this save folds none of it, and the next save, which
// has all of its records, folds it whole.
func TestTrimLedger_AnOperationIntoThisSavesRecordsStillTrims(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	recs := perClassUpload("u1", t0, 4) // three persisted, one this save's
	kept, carried := trimLedger(recs, 3, 2, nil)
	assert.Len(t, kept, 4, "the operation reaches into this save's records: not folded yet")
	assert.Empty(t, carried)

	kept, carried = trimLedger(kept, 4, 2, carried) // the next save
	assert.Empty(t, kept, "folded whole")
	assert.Equal(t, 4, carried["p"].Records)
	assert.Equal(t, 1, carried["p"].operations(), "as one operation")
}

// TestNewManager_BudgetPeriodThresholds pins the review's point 4: a budget
// period's alert threshold has no default, so one written without it sends no
// threshold alert, only the over-budget one, and nothing said so. Its
// thresholds and limits weren't checked as a project's are either.
func TestNewManager_BudgetPeriodThresholds(t *testing.T) {
	isolateBudgetStore(t)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	_, err := NewManager(&config.CostControlConfig{
		BudgetPeriods: []config.BudgetPeriod{{Type: config.BudgetPeriodMonthly, MaxBudget: 100}},
	}, aws.Config{}, logger)
	require.NoError(t, err)
	assert.Contains(t, logs.String(), "alert_threshold", "a period without a threshold is named")

	logs.Reset()
	_, err = NewManager(&config.CostControlConfig{MaxMonthlyBudget: 100}, aws.Config{}, logger)
	require.NoError(t, err)
	assert.Contains(t, logs.String(), "alert_threshold", "so is the monthly budget without one")

	logs.Reset()
	_, err = NewManager(&config.CostControlConfig{
		BudgetPeriods: []config.BudgetPeriod{{Type: config.BudgetPeriodMonthly, MaxBudget: 100, AlertThreshold: 0.8}},
	}, aws.Config{}, logger)
	require.NoError(t, err)
	assert.NotContains(t, logs.String(), "alert_threshold", "a period with a threshold isn't")

	for name, p := range map[string]config.BudgetPeriod{
		"NaN threshold":   {Type: config.BudgetPeriodMonthly, MaxBudget: 100, AlertThreshold: math.NaN()},
		"NaN volume":      {Type: config.BudgetPeriodMonthly, MaxBudget: 100, AlertThreshold: 0.8, VolumeAlertThreshold: math.NaN()},
		"infinite budget": {Type: config.BudgetPeriodMonthly, MaxBudget: math.Inf(1), AlertThreshold: 0.8},
	} {
		_, err := NewManager(&config.CostControlConfig{BudgetPeriods: []config.BudgetPeriod{p}}, aws.Config{}, logger)
		assert.ErrorContains(t, err, "budget_periods[0]", name)
	}
}
