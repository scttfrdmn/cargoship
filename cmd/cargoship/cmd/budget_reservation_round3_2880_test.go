package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/migration"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// #2880 review, round 3: a completed run whose cost record failed left its
// reservation with a resume as the way on, which has nothing to do; and a
// migration without --keep-temp, whose extracted files are removed, said
// to resume it.

func TestRecordCompletedCost_ACompletedRunNoRecordCountsIsLeftForReconcile(t *testing.T) {
	for name, tc := range map[string]struct {
		completed bool
		says      []string
		not       string
	}{
		"a completed run": {completed: true, says: []string{"upload upload-8 is complete, but no record counts it",
			"`cargoship budget reconcile a --location s3://b/p --adopt --apply` records it, and then " +
				"`cargoship budget release upload-8` removes the reservation"}, not: "cargoship resume"},
		"a run that didn't complete": {says: []string{"`cargoship resume upload-8`"}, not: "budget reconcile"},
	} {
		t.Run(name, func(t *testing.T) {
			store, load := sharedCeiling(t)
			ctx := context.Background()
			mgr := gateManager(t, store)
			hold, err := enforceBudgetCaps(ctx, io.Discard, mgr, "a", "STANDARD", "us-east-1", load)
			require.NoError(t, err)
			nameBudgetHold(io.Discard, hold, "upload-8")
			ranBudgetHold(io.Discard, hold, storedRun, "")
			require.NoError(t, os.WriteFile(store, []byte("{not json"), 0o600)) // the record fails, retried too
			got := recordCompletedCost(ctx, io.Discard, mgr, completedCost{projectID: "a", storageClass: "STANDARD",
				region: "us-east-1", uploadID: "upload-8", bytes: 1 << 20, stored: 1 << 20, objects: 1, location: "s3://b/p",
				hold: hold, completed: tc.completed})
			require.Equal(t, costFailed, got)
			var warn bytes.Buffer
			endBudgetHold(&warn, hold)
			assert.Equal(t, []string{"upload-8"}, heldUploads(t, store), "no record counts it, so it stays")
			for _, s := range tc.says {
				assert.Contains(t, warn.String(), s)
			}
			assert.NotContains(t, warn.String(), tc.not)
		})
	}
}

func TestMigrateBudget_WithoutKeepTempSaysDeleteItNotResumeIt(t *testing.T) {
	store, load := sharedCeiling(t)
	var warn bytes.Buffer
	b := &migrateBudget{warn: &warn, mgr: gateManager(t, store), projectID: "a", storageClass: "STANDARD", region: "us-east-1",
		location: "s3://b/p"}
	var cfg migration.MigratorConfig
	b.hook(&cfg)
	require.NoError(t, cfg.BeforeUpload(context.Background(), int64(load.sizeGB*(1<<30)), 1, pipeline.ArchiveMembers{}))
	cfg.UploadStarting("20261227-migrate01")
	cfg.UploadRan(storedRun)
	b.end()
	assert.Equal(t, []string{"20261227-migrate01"}, heldUploads(t, store), "left: what it stored no record counts")
	assert.Contains(t, warn.String(), "It can't be resumed, since its source is gone. To delete what it stored: "+
		"`cargoship delete s3://b/p/uploads/20261227-migrate01 --dry-run` lists what S3 holds of it; delete that "+
		"(`cargoship delete s3://b/p/uploads/20261227-migrate01`), and once the dry run, run again, finds nothing stored, "+
		"`cargoship budget release 20261227-migrate01` removes the reservation")
	assert.NotContains(t, warn.String(), "cargoship resume")
	data, err := os.ReadFile(filepath.Join(filepath.Dir(store), "budgets.reservations.json"))
	require.NoError(t, err)
	assert.Contains(t, string(data), `"no_resume": true`, "so another gate's refusal says so too")

	_, err = enforceBudgetCaps(context.Background(), io.Discard, gateManager(t, store), "a", "STANDARD", "us-east-1", load)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "its source is gone, so it can't be resumed")
	assert.NotContains(t, err.Error(), "cargoship resume")
}
