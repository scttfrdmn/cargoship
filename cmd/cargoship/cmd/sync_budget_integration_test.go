//go:build integration

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// useBudgetStore points the budget store at a fresh file for this test.
func useBudgetStore(t *testing.T) {
	t.Helper()
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
}

func runBudgetCmd(t *testing.T, args ...string) {
	t.Helper()
	var out bytes.Buffer
	c := NewBudgetCmd()
	c.SetArgs(args)
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	require.NoError(t, c.Execute(), out.String())
}

// recordedVolumeGB is the volume the budget store has recorded for project.
func recordedVolumeGB(t *testing.T, project string) float64 {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	st, err := mgr.GetProjectBudgetStatus(project)
	require.NoError(t, err)
	return st.CurrentVolumeGB
}

// A source well over the tiny caps below.
func budgetSource(t *testing.T) string {
	t.Helper()
	return writeSourceTree(t, map[string]string{
		"a.bin": "cargoship-test " + strings.Repeat("a", 64<<10),
		"b.bin": "cargoship-test " + strings.Repeat("b", 64<<10),
	})
}

const tinyGB = "0.00001" // ~10 KB

// TestSync_EnforcesTheGlobalVolumeCap pins #991: sync performed no budget or
// volume check, so a cron'd sync ran past every cap.
func TestSync_EnforcesTheGlobalVolumeCap(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "--global", "--volume", tinyGB)
	src := budgetSource(t)
	prefix := fmt.Sprintf("sync-cap-%d", time.Now().UnixNano())

	err := runSyncCmd(t, e, src, prefix)
	require.Error(t, err, "sync must refuse a cycle over the global volume cap")
	var quota *cost.VolumeQuotaExceededError
	assert.True(t, errors.As(err, &quota), "want a VolumeQuotaExceededError, got %v", err)
	assert.Empty(t, e.keys(t, prefix), "nothing may be written over the cap")

	require.NoError(t, runSyncCmd(t, e, src, prefix, "--ignore-budget"), "--ignore-budget skips the check")
	assert.NotEmpty(t, e.keys(t, prefix))
}

// TestSync_ProjectBudgetGatesAndRecords: --project attributes a sync to a
// project budget, records what it stored, and refuses the cycle that would
// exceed the quota.
func TestSync_ProjectBudgetGatesAndRecords(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "syncproj", "--volume", "1")
	src := budgetSource(t)
	prefix := fmt.Sprintf("sync-proj-%d", time.Now().UnixNano())

	require.NoError(t, runSyncCmd(t, e, src, prefix, "--project", "syncproj"))
	assert.Positive(t, recordedVolumeGB(t, "syncproj"), "a completed sync must be recorded against its project")

	runBudgetCmd(t, "set", "syncproj", "--volume", tinyGB)
	require.NoError(t, os.WriteFile(filepath.Join(src, "c.bin"), []byte("cargoship-test "+strings.Repeat("c", 64<<10)), 0o600))
	err := runSyncCmd(t, e, src, prefix, "--project", "syncproj")
	var quota *cost.VolumeQuotaExceededError
	require.True(t, errors.As(err, &quota), "want a VolumeQuotaExceededError, got %v", err)
	assert.Equal(t, "syncproj", quota.ProjectID)
}

// TestRunOneSync_RecordsPerWriterVolume: the ghostship engine gated each cycle
// on the writer's quota but never recorded what it stored, so the quota never
// filled.
func TestRunOneSync_RecordsPerWriterVolume(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "w-budget", "--volume", "1")
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	src := budgetSource(t)
	abs, err := filepath.Abs(src)
	require.NoError(t, err)

	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: "writers/w-budget", sourcePath: abs, region: testRegion,
		writerID: "w-budget", projectID: "w-budget", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
		costMgr: mgr}
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	require.NotNil(t, res.Result)
	assert.Positive(t, recordedVolumeGB(t, "w-budget"), "the cycle must be recorded, and persisted, against the writer")
}

// TestResume_EnforcesBudget: resume had no pre-write budget gate.
func TestResume_EnforcesBudget(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "resproj", "--volume", tinyGB)
	src := budgetSource(t)
	id := fmt.Sprintf("20261130-%08x", time.Now().UnixNano()&0xffffffff)
	require.NoError(t, resume.SaveState(&resume.UploadState{
		UploadID: id, StartTime: time.Now(), SourceDir: src, Bucket: e.bucket, Prefix: "resume-budget",
		Region: testRegion, StorageClass: "STANDARD", TotalFiles: 2, TotalBytes: 2 * 64 << 10,
		Settings: &resume.UploadSettings{ProjectID: "resproj", FileChecksums: true},
	}))
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

	// Under a parent, as on the real command line: a parentless command with
	// subcommands takes an argument as an unknown subcommand.
	var out bytes.Buffer
	root := &cobra.Command{Use: "cargoship", SilenceUsage: true}
	root.AddCommand(NewResumeCmd())
	root.SetArgs([]string{"resume", id})
	root.SetOut(&out)
	root.SetErr(&out)
	err := root.Execute()
	var quota *cost.VolumeQuotaExceededError
	require.True(t, errors.As(err, &quota), "resume must refuse an upload over the quota, got %v", err)
	assert.Equal(t, "resproj", quota.ProjectID)
	assert.Empty(t, e.keys(t, "resume-budget"), "nothing may be written over the quota")
}

// TestUpload_RecordsUnprojectedIntoAnExistingStore pins #1211: upload recorded
// its cost only with --project, so an upload without one never counted toward
// the global ceiling. #1204's rule applies: it records into an existing budget
// store, and an unbudgeted upload never creates one.
func TestUpload_RecordsUnprojectedIntoAnExistingStore(t *testing.T) {
	e := newUploadEmulator(t)
	src := budgetSource(t)

	t.Run("no store: none is created", func(t *testing.T) {
		store := filepath.Join(t.TempDir(), "budgets.json")
		t.Setenv("CARGOSHIP_BUDGET_STORE", store)
		_, err := e.upload(t, src, fmt.Sprintf("up-nostore-%d", time.Now().UnixNano()))
		require.NoError(t, err)
		_, err = os.Stat(store)
		assert.True(t, os.IsNotExist(err), "an unbudgeted upload must not create a budget store")
	})

	t.Run("existing store: the global ceiling fills", func(t *testing.T) {
		useBudgetStore(t)
		runBudgetCmd(t, "set", "--global", "--volume", "1000")
		_, err := e.upload(t, src, fmt.Sprintf("up-global-%d", time.Now().UnixNano()))
		require.NoError(t, err)
		mgr, err := loadCostManager(context.Background())
		require.NoError(t, err)
		assert.Positive(t, mgr.GetGlobalTeamBudgetStatus().CurrentVolumeGB,
			"an upload without --project must count toward the global ceiling")
	})
}
