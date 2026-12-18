package cmd

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// listingRecordOf is the listing record's file beside a local store whose
// accrual ledger is sibling.
func listingRecordOf(sibling string) string {
	return strings.TrimSuffix(sibling, ".accrual.json") + ".accrual-listings.json"
}

// TestBudgetReconcile_AListingRecordThatIsntWrittenPrintsWhatTheLedgerGot
// (#2066 review, L2): a run with --apply whose ledger is written, but
// whose listing record isn't, as another writer left it unreadable while
// the run listed, prints the report of what it wrote, then exits 1.
// Before, it printed nothing, so what the ledger got was said nowhere, and
// a rerun no longer shows it.
func TestBudgetReconcile_AListingRecordThatIsntWrittenPrintsWhatTheLedgerGot(t *testing.T) {
	sibling := reconcileStore(t)
	record := listingRecordOf(sibling)
	recordUpload(t, "p", "up-1", cargoconfig.StorageClassStandard, 1000, 2)
	f := &fakeBuckets{pageSize: 1}
	storeUpload(f, "up-1", 1000, s3types.ObjectStorageClassStandard)
	out, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/p"}, apply: true})
	require.NoError(t, err, out)
	require.FileExists(t, record)

	f.objects = nil // deleted outside CargoShip
	list := func(ctx context.Context, bucket string) (reconcileClient, func() string, error) {
		require.NoError(t, os.WriteFile(record, []byte("{"), 0o600))
		return f.lister()(ctx, bucket)
	}
	var buf bytes.Buffer
	err = runBudgetReconcile(context.Background(), &buf, "", reconcileOptions{project: "p", apply: true}, list)
	require.ErrorIs(t, err, cost.ErrListingsNotRecorded)
	assert.NotErrorIs(t, err, ErrUsage, "it exits 1")
	assert.Contains(t, err.Error(), "the accrual ledger was written, but the listing record wasn't written")
	assert.Contains(t, buf.String(), "Written to the accrual ledger: closes 1,", "what the ledger got")
	assert.Contains(t, buf.String(), "gone")
}

// TestBudgetReconcile_AnUnreadableListingRecordWarnsADryRun (#2066 review,
// L3): a dry run whose listing record can't be read runs, warning that no
// listing bounds a move on it, and that moving the record aside is safe; a
// run with --apply is refused, saying so.
func TestBudgetReconcile_AnUnreadableListingRecordWarnsADryRun(t *testing.T) {
	sibling := reconcileStore(t)
	recordUpload(t, "p", "up-1", cargoconfig.StorageClassStandard, 1000, 2)
	f := &fakeBuckets{pageSize: 1}
	storeUpload(f, "up-1", 1000, s3types.ObjectStorageClassStandard)
	require.NoError(t, os.WriteFile(listingRecordOf(sibling), []byte("{"), 0o600))

	var out, stderr bytes.Buffer
	o := reconcileOptions{project: "p", locations: []string{"s3://b/p"}, stderr: &stderr}
	require.NoError(t, runBudgetReconcile(context.Background(), &out, "", o, f.lister()), out.String())
	assert.Contains(t, out.String(), "Dry run")
	assert.Contains(t, stderr.String(), "warning: the listing record can't be read, so no listing bounds a move made by S3 Replication on this run")
	assert.Contains(t, stderr.String(), "moving it aside loses what it records")

	o.apply = true
	err := runBudgetReconcile(context.Background(), &out, "", o, f.lister())
	require.ErrorIs(t, err, cost.ErrBudgetStoreCorrupt)
	assert.Contains(t, err.Error(), "moving it aside loses what it records")
	// #2558 review, L1: and names what losing its files_at costs.
	assert.Contains(t, err.Error(), "can take the upload's entry of its own data at the prefix as typed to stand for those files once that data is deleted, and book the deletion nowhere")
}

// TestBudgetReconcile_ARecordANewerCargoshipWroteSaysUpgrade (#2066 review,
// round 2, N1): the dry run's warning, and the refusal of --apply, for a
// listing record a newer cargoship wrote say to upgrade, not to move it
// aside, which would lose the newer release's record. Before, the warning
// said "moved aside or restored" whatever the cause.
func TestBudgetReconcile_ARecordANewerCargoshipWroteSaysUpgrade(t *testing.T) {
	sibling := reconcileStore(t)
	recordUpload(t, "p", "up-1", cargoconfig.StorageClassStandard, 1000, 2)
	f := &fakeBuckets{pageSize: 1}
	storeUpload(f, "up-1", 1000, s3types.ObjectStorageClassStandard)
	require.NoError(t, os.WriteFile(listingRecordOf(sibling), []byte(`{"format": 3}`), 0o600))

	var out, stderr bytes.Buffer
	o := reconcileOptions{project: "p", locations: []string{"s3://b/p"}, stderr: &stderr}
	require.NoError(t, runBudgetReconcile(context.Background(), &out, "", o, f.lister()), out.String())
	assert.Contains(t, stderr.String(), "upgrade cargoship to a release that reads it")
	assert.NotContains(t, stderr.String(), "moved aside")
	assert.NotContains(t, stderr.String(), "moving it aside loses what it records")

	o.apply = true
	err := runBudgetReconcile(context.Background(), &out, "", o, f.lister())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "upgrade cargoship to a release that reads it")
}
