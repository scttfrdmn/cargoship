//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// assertResumedUnderProject checks the `cargoship resume` of the interrupted
// cycle id, whose project is project (#1897): the resume is gated on the
// project's volume quota, and the completed upload's ledger entries are
// opened under the project, which records its volume.
func assertResumedUnderProject(t *testing.T, id, project string) {
	t.Helper()
	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
	st, err := resume.LoadState(id)
	require.NoError(t, err)
	require.NotNil(t, st.Settings)
	assert.Equal(t, project, st.Settings.ProjectID, "the cycle's resume state records its project")

	// The gate: what is left to upload is over the project's quota.
	runBudgetCmd(t, "set", project, "--volume", tinyGB)
	out, err := runResumeCmd(t, id)
	var quota *cost.VolumeQuotaExceededError
	// A resume that isn't gated completes the upload, which the ledger
	// checks below then see.
	if assert.True(t, errors.As(err, &quota), "the resume is gated on the project's quota, got %v: %s", err, out) {
		assert.Equal(t, project, quota.ProjectID)
		require.True(t, resume.StateExists(id), "a refused resume keeps the state")
		runBudgetCmd(t, "set", project, "--volume", "1")
		out, err = runResumeCmd(t, id)
	}
	require.NoError(t, err, out)
	entries := ledgerEntriesOf(t, id)
	require.NotEmpty(t, entries, "the completed upload is recorded")
	for _, en := range entries {
		assert.Equal(t, project, en.Project, "its ledger entry is opened under the cycle's project: %+v", en)
	}
	assert.Positive(t, recordedVolumeGB(t, project), "the project's volume counts it")
}

// TestResume_AnInterruptedSyncRecordsUnderItsProject pins #1897: `sync
// --project P` gated and recorded its own cost under P, but didn't record P
// in its resume state. So `cargoship resume` of an interrupted one checked
// only the global ceiling, and recorded the completed upload under no
// project, where P's budget never saw it.
func TestResume_AnInterruptedSyncRecordsUnderItsProject(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "syncproj", "--volume", "1")
	src := interruptedSource(t)
	prefix := fmt.Sprintf("sync-1897-%d", time.Now().UnixNano())
	id := e.interruptedCycle(t, prefix, func(ctx context.Context, endpoint string) error {
		return e.syncCmdIn(ctx, t, endpoint, src, prefix, "--project", "syncproj")
	})
	assertResumedUnderProject(t, id, "syncproj")
}

// TestResume_AnInterruptedGhostshipCycleRecordsUnderItsWriter pins #1897
// for a ghostship cycle: its project is the writer id, which it gates and
// records under (#629, #991), and its resume state recorded none, so
// `cargoship resume` of an interrupted cycle recorded it under no project,
// and the writer's quota never filled with it.
func TestResume_AnInterruptedGhostshipCycleRecordsUnderItsWriter(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "w1", "--volume", "1")
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	src := interruptedSource(t)
	p := fleetCycleParams(t, e, src, e.s3)
	p.projectID, p.costMgr = p.writerID, mgr // as ghostship run sets them
	id := e.interruptedCycle(t, p.prefix, func(ctx context.Context, endpoint string) error {
		held := p
		held.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint) })
		_, err := runOneSync(ctx, held)
		return err
	})
	assertResumedUnderProject(t, id, "w1")
}

// TestResume_AGhostshipCycleWithNoBudgetStoreStartsNone keeps the rule a
// cycle records its cost by (#991): only into a budget store that exists,
// so an agent with no budget doesn't start one. Its resume state names the
// writer only then (#1897), since a resume records under the project a
// state names whether a store exists or not, and so would start one.
func TestResume_AGhostshipCycleWithNoBudgetStoreStartsNone(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	require.False(t, budgetStoreExists())
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	src := interruptedSource(t)
	p := fleetCycleParams(t, e, src, e.s3)
	p.projectID, p.costMgr = p.writerID, mgr
	id := e.interruptedCycle(t, p.prefix, func(ctx context.Context, endpoint string) error {
		held := p
		held.s3Client = s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint) })
		_, err := runOneSync(ctx, held)
		return err
	})
	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
	st, err := resume.LoadState(id)
	require.NoError(t, err)
	require.NotNil(t, st.Settings)
	assert.Empty(t, st.Settings.ProjectID, "with no budget store, the state names no project")

	out, err := runResumeCmd(t, id)
	require.NoError(t, err, out)
	assert.False(t, budgetStoreExists(), "the resume of a cycle on an agent with no budget store starts none")
}
