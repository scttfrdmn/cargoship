//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// storeOf is the budget store the test's commands use (useBudgetStore).
func storeOf(t *testing.T) string {
	t.Helper()
	store := os.Getenv("CARGOSHIP_BUDGET_STORE")
	require.NotEmpty(t, store)
	return store
}

// requireReleased checks that the budget gate reserved what it let through
// (#2880), so the store's reservations file was written, and that the
// command released it as it returned, so the file holds none.
func requireReleased(t *testing.T, what string) {
	t.Helper()
	store := os.Getenv("CARGOSHIP_BUDGET_STORE")
	_, err := os.Stat(filepath.Join(filepath.Dir(store), "budgets.reservations.json"))
	require.NoError(t, err, "%s: the gate reserves what it lets through", what)
	assert.Empty(t, heldUploads(t, store), "%s: the reservation is released as the command returns", what)
}

// TestBudgetGate_EachWriterReleasesItsReservation (#2880): every command the
// budget gate checks reserves what the gate lets through and releases it as
// it returns, once its record counts what it stored: upload, sync, create
// upload, migrate, resume, and a ghostship run cycle. A resume that fails
// before its run stores anything releases it too (#2880 review: one that
// stops after its run started leaves it, as
// TestCreateUpload_ASignalLeavesTheBudgetReservationForItsResume shows).
func TestBudgetGate_EachWriterReleasesItsReservation(t *testing.T) {
	e := newUploadEmulator(t)
	useBudget := func(t *testing.T) {
		t.Helper()
		useBudgetStore(t)
		runBudgetCmd(t, "set", "resv", "--cost", "1000")
	}
	stamp := func(name string) string { return fmt.Sprintf("%s-%d", name, time.Now().UnixNano()) }

	t.Run("upload", func(t *testing.T) {
		useBudget(t)
		require.NoError(t, e.gatedUploadOf(t, budgetSource(t), stamp("resv-up"), "--project", "resv"))
		requireReleased(t, "upload")
	})
	t.Run("sync", func(t *testing.T) {
		useBudget(t)
		require.NoError(t, runSyncCmd(t, e, budgetSource(t), stamp("resv-sync"), "--project", "resv"))
		requireReleased(t, "sync")
	})
	t.Run("create upload", func(t *testing.T) {
		useBudget(t)
		out, err := e.createUpload(t, budgetSource(t), "--prefix", stamp("resv-create"), "--project", "resv")
		require.NoError(t, err, out)
		requireReleased(t, "create upload")
	})
	t.Run("migrate", func(t *testing.T) {
		useBudget(t)
		key := "legacy/" + stamp("resv") + ".tar.gz"
		putLegacyArchive(t, e, key, migrateSource("resv"))
		out, err := e.runMigrate(t, key, stamp("resv-migrate"), "--project", "resv")
		require.NoError(t, err, out)
		requireReleased(t, "migrate")
	})
	t.Run("a ghostship run cycle", func(t *testing.T) {
		useBudget(t)
		mgr, err := loadCostManager(context.Background())
		require.NoError(t, err)
		abs, err := filepath.Abs(budgetSource(t))
		require.NoError(t, err)
		p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: "writers/resv", sourcePath: abs, region: testRegion,
			writerID: "resv", projectID: "resv", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
			costMgr: mgr}
		res, err := runOneSync(context.Background(), p)
		require.NoError(t, err)
		require.NotNil(t, res.Result)
		requireReleased(t, "a ghostship run cycle")
	})
	t.Run("a resume that fails before its run starts", func(t *testing.T) {
		useBudget(t)
		id := fmt.Sprintf("20261227-%08x", time.Now().UnixNano()&0xffffffff)
		// A state whose upload the resume can't start: its bucket doesn't
		// exist, which the pipeline finds before it stores anything.
		require.NoError(t, resume.SaveState(&resume.UploadState{
			UploadID: id, StartTime: time.Now(), SourceDir: budgetSource(t), Bucket: "no-such-bucket-2880", Prefix: "resv-resume",
			Region: testRegion, StorageClass: "STANDARD", TotalFiles: 2, TotalBytes: 2 * 64 << 10,
			Settings: &resume.UploadSettings{ProjectID: "resv", FileChecksums: true},
		}))
		t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
		var out bytes.Buffer
		root := &cobra.Command{Use: "cargoship", SilenceUsage: true}
		root.AddCommand(NewResumeCmd())
		root.SetArgs([]string{"resume", id})
		root.SetOut(&out)
		root.SetErr(&out)
		require.Error(t, root.Execute(), out.String())
		requireReleased(t, "a resume that stored nothing")
	})
}
