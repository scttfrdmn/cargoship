package cost

import (
	"bytes"
	"context"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestS3Store_LoadKeysAProjectByItsObject pins round 4 of the #1609 review,
// point 11: global.json names the project objects by their keys (Save writes
// a budget to the object of its map key), but a read filed each object under
// the project ID inside it. Where the two differ (a hand-edited or imported
// object), global.json named an object no read found, so every Load backed off
// and warned, and a Save wrote the budget to a second object.
func TestS3Store_LoadKeysAProjectByItsObject(t *testing.T) {
	f := newFakeS3()
	seedObject(f, ".cargoship/global.json", globalDoc{Version: StoreVersion, ProjectObjects: []string{"a"}})
	seedObject(f, ".cargoship/projects/a.json", projectDoc{Version: StoreVersion,
		Budget: config.ProjectBudget{ProjectID: "b", MaxBudget: 10}})
	s := newTestS3Store(f)
	waits := 0
	s.wait = func(int) { waits++ }

	state, tok, err := s.Load()
	require.NoError(t, err)
	assert.Zero(t, waits, "a read that met no move stands")
	require.Contains(t, state.ProjectBudgets, "a", "filed under its object's key")
	assert.Equal(t, 10.0, state.ProjectBudgets["a"].MaxBudget)

	require.NoError(t, s.Save(state, tok))
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.NotContains(t, f.objects, ".cargoship/projects/b.json", "the budget stays in its object")
}

// TestNewManager_ValidatesAProjectsOwnBudgetPeriod pins point 12:
// validateConfigBudgets checked the budget periods and every project budget's
// limits, but not a project's own budget_period, which configuredBudgetPeriod
// reads first.
func TestNewManager_ValidatesAProjectsOwnBudgetPeriod(t *testing.T) {
	isolateBudgetStore(t)
	for name, p := range map[string]config.BudgetPeriod{
		"threshold above 1": {Type: config.BudgetPeriodMonthly, MaxBudget: 10, AlertThreshold: 1.5},
		"NaN limit":         {Type: config.BudgetPeriodMonthly, MaxBudget: math.NaN()},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := &config.CostControlConfig{ProjectBudgets: map[string]config.ProjectBudget{
				"p": {ProjectID: "p", MaxBudget: 10, AlertThreshold: 0.8, BudgetPeriod: &p},
			}}
			_, err := NewManager(cfg, aws.Config{}, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), `cost_control.project_budgets["p"].budget_period`)
		})
	}
}

// TestS3Store_LoadStopsWaitingWhenCancelled pins point 13: the backoff between
// a Load's reads was time.Sleep, so Ctrl-C waited it out.
func TestS3Store_LoadStopsWaitingWhenCancelled(t *testing.T) {
	f := newFakeS3()
	seedObject(f, ".cargoship/global.json", globalDoc{Version: StoreVersion})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := newS3Store(ctx, &churningS3{fakeS3: f}, "test-bucket", ".cargoship/", nil) // the real backoff
	_, _, err := s.Load()
	require.ErrorIs(t, err, context.Canceled)
}

// moveAfterConflictS3 hides project p's object from the first listing after
// each conditional write that lost, as a `budget set` moving records into it
// would, and makes every write of global.json lose.
type moveAfterConflictS3 struct {
	*fakeS3
	hideNext bool
}

func (m *moveAfterConflictS3) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	out, err := m.fakeS3.PutObject(ctx, in, opts...)
	if isPreconditionFailed(err) {
		m.hideNext = true
	}
	return out, err
}

func (m *moveAfterConflictS3) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	out, err := m.fakeS3.ListObjectsV2(ctx, in, opts...)
	if err != nil || !m.hideNext {
		return out, err
	}
	m.hideNext = false
	kept := out.Contents[:0]
	for _, o := range out.Contents {
		if aws.ToString(o.Key) != ".cargoship/projects/p.json" {
			kept = append(kept, o)
		}
	}
	out.Contents = kept
	return out, nil
}

// TestSaveMerged_ARereadDoesNotNestTheLoadRetries pins point 13's second
// half: each of saveMerged's attempts re-read the store with a full Load, so
// a read that met a move retried up to loadAttempts times, with backoffs,
// inside each of up to maxMergeSaveAttempts attempts. A save's re-read is one
// read now, and a move it meets is another attempt for saveMerged.
func TestSaveMerged_ARereadDoesNotNestTheLoadRetries(t *testing.T) {
	f := newFakeS3()
	seedObject(f, ".cargoship/global.json", globalDoc{Version: StoreVersion, ProjectObjects: []string{"p"}})
	seedObject(f, ".cargoship/projects/p.json", projectDoc{Version: StoreVersion,
		Budget: config.ProjectBudget{ProjectID: "p", MaxBudget: 10}})
	f.alwaysFail412[".cargoship/global.json"] = true
	s := newS3Store(context.Background(), &moveAfterConflictS3{fakeS3: f}, "test-bucket", ".cargoship/", nil)
	innerWaits := 0
	s.wait = func(int) { innerWaits++ }

	// No project: it goes in global.json, so every attempt writes it.
	r := CostRecord{Operation: "upload", Cost: 1, Timestamp: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	d := ledgerDelta{addedRecords: []CostRecord{r}, baseRecords: map[string]int{recordKey(r): 0}}
	err := saveMerged(s, d, noWait)
	require.ErrorIs(t, err, ErrBudgetStoreConflict, "every write of global.json loses")

	assert.Zero(t, innerWaits, "no Load retries inside an attempt")
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.LessOrEqual(t, f.lists, maxMergeSaveAttempts, "one read per attempt")
}

// TestS3Store_WarnsThroughItsLoggerWithQuotedIDs pins point 14: the warning
// for a global.json naming an object that's gone went to the global slog
// default, and named the project IDs unquoted.
func TestS3Store_WarnsThroughItsLoggerWithQuotedIDs(t *testing.T) {
	f := newFakeS3()
	seedObject(f, ".cargoship/global.json", globalDoc{Version: StoreVersion, ProjectObjects: []string{"gone x"}})
	s := newTestS3Store(f)
	s.wait = noWait
	var logs bytes.Buffer
	s.logger = slog.New(slog.NewTextHandler(&logs, nil))

	_, _, err := s.Load()
	require.NoError(t, err)
	assert.Contains(t, logs.String(), "names project objects that don't exist")
	assert.Contains(t, logs.String(), `\"gone x\"`, "the ID is quoted")
}
