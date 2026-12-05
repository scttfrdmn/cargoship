package cost

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestOperationCount_PerClassRecordsAreOneUpload pins #1609 (1): an
// --auto-tier upload is recorded as one record per storage class (#1497), and
// each record counted as a file in ProjectSummary.TotalFiles (`cost project`)
// and the compliance report, and as an operation in cost_per_operation. One
// upload in three classes counted as three.
func TestOperationCount_PerClassRecordsAreOneUpload(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(&config.CostControlConfig{}, aws.Config{}, nil)
	require.NoError(t, err)
	ctx := context.Background()
	const gb = int64(1 << 30)
	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "u1", []ClassUsage{
		{StorageClass: config.StorageClassStandard, SizeBytes: gb, Objects: 10},
		{StorageClass: config.StorageClassStandardIA, SizeBytes: gb, Objects: 10},
		{StorageClass: config.StorageClassGlacierIR, SizeBytes: gb, Objects: 10},
	}, "us-east-1", "u1", "p1609", nil))
	require.NoError(t, m.RecordCompletedUpload(ctx, "u2", gb, 10, config.StorageClassStandard, "us-east-1", "u2", "p1609", nil))

	r := m.GetReporter()
	require.Len(t, r.SnapshotRecords(), 4, "one record per class")

	s, err := r.GetProjectSummary("p1609")
	require.NoError(t, err)
	assert.Equal(t, 2, s.TotalFiles, "two uploads")

	rep, err := r.GenerateReport(ctx, "today")
	require.NoError(t, err)
	assert.InDelta(t, rep.TotalCost/2, rep.Trends.CostPerOperation, 1e-12, "two operations")

	c, err := r.GenerateNSFComplianceReport("p1609", "G-1")
	require.NoError(t, err)
	assert.Equal(t, int64(2), c.TotalFiles, "two uploads")
}

// TestBudgetLimits_NotFinite pins #1609 (2) in the library: an infinite or
// NaN limit passed the store's checks and failed later, when the store was
// written, with "json: unsupported value".
func TestBudgetLimits_NotFinite(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(&config.CostControlConfig{}, aws.Config{}, nil)
	require.NoError(t, err)
	for _, v := range []float64{math.Inf(1), math.NaN()} {
		err := m.SetProjectBudget("p", v, 0, 0.8, 0.75)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "json")
		assert.Contains(t, err.Error(), "finite")

		err = m.SetProjectBudget("p", 0, v, 0.8, 0.75)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "finite")

		err = m.SetGlobalBudget(v, 0, 0.8, 0.75)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "finite")

		err = m.SetProjectBudget("p", 10, 0, v, 0.75)
		require.Error(t, err, "a NaN or infinite threshold")
	}
	assert.Empty(t, m.ListProjectBudgets(), "nothing was set")
}

// TestAlertTriggered_GlobalAndProjectAgree pins #1609 (7): the team ceiling
// raised its alert at the threshold (>=), a project only past it (>), so a
// project and the global budget at the same fraction disagreed. Both alert
// past the threshold, as the budgets guide says.
func TestAlertTriggered_GlobalAndProjectAgree(t *testing.T) {
	isolateBudgetStore(t)
	m, err := NewManager(&config.CostControlConfig{}, aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.SetProjectBudget("p", 10, 10, 0.5, 0.5))
	require.NoError(t, m.SetGlobalBudget(10, 10, 0.5, 0.5))
	m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", ProjectID: "p", Cost: 5, SizeGB: 5})

	project, err := m.GetProjectBudgetStatus("p")
	require.NoError(t, err)
	global := m.GetGlobalTeamBudgetStatus()
	require.Equal(t, 0.5, project.BudgetUsed)
	require.Equal(t, 0.5, global.BudgetUsed)
	assert.False(t, project.AlertTriggered, "at the threshold, not past it")
	assert.Equal(t, project.AlertTriggered, global.AlertTriggered, "cost")
	assert.Equal(t, project.VolumeAlertTriggered, global.VolumeAlertTriggered, "volume")

	m.GetReporter().RecordCost(CostRecord{Operation: "upload", Service: "s3", ProjectID: "p", Cost: 0.01, SizeGB: 0.01})
	project, err = m.GetProjectBudgetStatus("p")
	require.NoError(t, err)
	global = m.GetGlobalTeamBudgetStatus()
	assert.True(t, project.AlertTriggered && global.AlertTriggered, "past the threshold: both")
	assert.True(t, project.VolumeAlertTriggered && global.VolumeAlertTriggered, "past the volume threshold: both")
}

// interleavedS3 runs before once, just before the first GetObject of key: a
// writer's save landing while a Load is between its list and its reads.
type interleavedS3 struct {
	*fakeS3
	key    string
	before func()
	done   bool
}

func (s *interleavedS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if !s.done && aws.ToString(in.Key) == s.key {
		s.done = true
		s.before()
	}
	return s.fakeS3.GetObject(ctx, in, opts...)
}

// TestS3Store_LoadDuringABudgetMove pins #1609 (3): `budget set` and `budget
// remove` move a project's records between global.json and the project's
// object in two writes, and Load lists the objects and then reads them one by
// one. A Load that listed before the move and read after it missed the
// records, so a gate reading then under-counted the spend.
func TestS3Store_LoadDuringABudgetMove(t *testing.T) {
	r := CostRecord{Timestamp: time.Unix(5, 0).UTC(), ProjectID: "p", JobID: "j", FileName: "f", Cost: 3, SizeGB: 1}
	globalKey := ".cargoship/global.json"
	projectKey := ".cargoship/projects/p.json"

	t.Run("budget set", func(t *testing.T) {
		f := newFakeS3()
		seedObject(f, globalKey, globalDoc{Version: StoreVersion, Records: []CostRecord{r}})
		writer := newTestS3Store(f)
		state, tok, err := writer.Load()
		require.NoError(t, err)
		state.ProjectBudgets["p"] = config.ProjectBudget{ProjectID: "p", MaxBudget: 10}

		// The reader has listed only global.json; the move lands before it reads it.
		reader := newS3Store(context.Background(), &interleavedS3{fakeS3: f, key: globalKey, before: func() {
			require.NoError(t, writer.Save(state, tok))
		}}, "test-bucket", ".cargoship/", nil)
		got, _, err := reader.Load()
		require.NoError(t, err)
		require.Contains(t, f.objects, projectKey, "the move happened")
		assert.Len(t, got.Records, 1, "the record is counted, from the project's object")
	})

	t.Run("budget remove", func(t *testing.T) {
		f := newFakeS3()
		seedObject(f, globalKey, globalDoc{Version: StoreVersion})
		seedObject(f, projectKey, projectDoc{Version: StoreVersion,
			Budget: config.ProjectBudget{ProjectID: "p", MaxBudget: 10}, Records: []CostRecord{r}})
		writer := newTestS3Store(f)
		state, tok, err := writer.Load()
		require.NoError(t, err)
		delete(state.ProjectBudgets, "p")

		// The reader has read global.json, without the record; the move lands
		// before it reads the project's object.
		reader := newS3Store(context.Background(), &interleavedS3{fakeS3: f, key: projectKey, before: func() {
			require.NoError(t, writer.Save(state, tok))
		}}, "test-bucket", ".cargoship/", nil)
		got, _, err := reader.Load()
		require.NoError(t, err)
		require.NotContains(t, f.objects, projectKey, "the move happened")
		assert.Len(t, got.Records, 1, "the record is counted, from global.json")
	})
}

// churningS3 adds a project object before every read of global.json, as a
// store that never stops changing.
type churningS3 struct {
	*fakeS3
	n int
}

func (s *churningS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if aws.ToString(in.Key) == ".cargoship/global.json" {
		s.n++
		seedObject(s.fakeS3, fmt.Sprintf(".cargoship/projects/p%d.json", s.n),
			projectDoc{Version: StoreVersion, Budget: config.ProjectBudget{ProjectID: fmt.Sprintf("p%d", s.n)}})
	}
	return s.fakeS3.GetObject(ctx, in, opts...)
}

// TestS3Store_LoadGivesUpOnAStoreThatKeepsChanging: a Load retries a read
// that saw the store change, but not forever. Its backoff is stubbed, so the
// test doesn't sleep through it.
func TestS3Store_LoadGivesUpOnAStoreThatKeepsChanging(t *testing.T) {
	f := newFakeS3()
	seedObject(f, ".cargoship/global.json", globalDoc{Version: StoreVersion})
	s := newS3Store(context.Background(), &churningS3{fakeS3: f}, "test-bucket", ".cargoship/", nil)
	s.wait = noWait
	_, _, err := s.Load()
	require.ErrorIs(t, err, ErrBudgetStoreConflict)
}
