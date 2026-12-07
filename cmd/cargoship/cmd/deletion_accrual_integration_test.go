//go:build integration

package cmd

import (
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// Each command that deletes uploads closes what S3 confirmed it deleted of
// their accrual entries (#1473), so deleted data stops accruing: delete,
// dataset prune, scuttle and ghostship scuttle --purge-data. After each, a
// reconcile finds the ledger as S3 lists the data.

// deletionStore points the budget store at a fresh file, with a project p,
// and prices at the fallback table's.
func deletionStore(t *testing.T) {
	t.Helper()
	useBudgetStore(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the table's prices
	runBudgetCmd(t, "set", "p", "--volume", "1")
}

// closesOf is the closes of upload id's accrual entries, by class.
func closesOf(t *testing.T, id string) map[cargoconfig.StorageClass][]cost.AccrualClose {
	t.Helper()
	out := map[cargoconfig.StorageClass][]cost.AccrualClose{}
	for _, e := range accrualEntryOf(t, id) {
		out[e.Class] = append(out[e.Class], e.Closes...)
	}
	return out
}

// assertReconciled checks that `budget reconcile p` finds nothing to change:
// the ledger holds what S3 lists.
func assertReconciled(t *testing.T) {
	t.Helper()
	out, err := reconcileCLI(t, "p")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Nothing to change.", "the ledger holds what is stored")
}

func TestDelete_ClosesTheUploadsAccrual(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	src := writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10), "b/c.txt": strings.Repeat("c", 32<<10)})
	id := e.uploadedIDWith(t, src, "del", "--project", "p", "--storage-class", "STANDARD_IA")
	require.Len(t, openEntriesOf(t, id), 1)
	url := "s3://" + e.bucket + "/del/uploads/" + id

	out, err := runOut(t, NewDeleteCmd(), url, "--dry-run", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Len(t, openEntriesOf(t, id), 1, "a dry run closes nothing")

	out, err = runOut(t, NewDeleteCmd(), url, "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Budget store: closed 1 accrual entry of what was deleted, booking $")
	assert.Empty(t, openEntriesOf(t, id))
	entries := accrualEntryOf(t, id)
	require.Len(t, entries, 1)
	en := entries[0]
	require.Len(t, en.Closes, 1)
	assert.True(t, en.Closes[0].Whole)
	assert.Equal(t, cost.CloseDelete, en.Closes[0].Reason)
	booked := en.Cost(en.Start, en.Start.AddDate(1, 0, 0))
	assert.Positive(t, booked.EarlyDeletion.ListCost, "STANDARD_IA deleted at once books the rest of its 30 days")
	assertReconciled(t)
}

func TestPrune_ClosesWhatItDeletedOfEachVersion(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1473 a v1\n", "b.txt": "cargoship-test 1473 b v1\n",
		"c.txt": "cargoship-test 1473 c, never changed\n"})
	require.NoError(t, e.sync(t, src, "ds", "--project", "p"))
	touchFile(t, src, "a.txt", "cargoship-test 1473 a v2, longer\n", time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, "ds", "--project", "p"))
	touchFile(t, src, "b.txt", "cargoship-test 1473 b v3, longer still\n", time.Now().Add(2*time.Minute))
	require.NoError(t, e.sync(t, src, "ds", "--project", "p"))
	ms := e.manifestsUnder(t, "ds")
	require.Len(t, ms, 3)
	sort.Slice(ms, func(i, j int) bool { return ms[i].VersionOrdinal < ms[j].VersionOrdinal })
	for _, m := range ms {
		require.True(t, m.IsDirectUpload(), "each version stores a file an object, so a prune deletes part of v1")
	}
	v1, v2, v3 := ms[0].UploadID, ms[1].UploadID, ms[2].UploadID

	e.pruneKeepLast(t, "ds", ms[0].DatasetID, "1")

	// v1's a.txt and b.txt are deleted, and its c.txt, which v3 names, is
	// left: v1's entry stays open on what the listing after finds.
	closes := closesOf(t, v1)[cargoconfig.StorageClassStandard]
	require.Len(t, closes, 1, "v1 is closed in part")
	c := closes[0]
	assert.False(t, c.Whole)
	assert.Equal(t, cost.ClosePrune, c.Reason)
	assert.EqualValues(t, 2, c.Objects, "a.txt and b.txt")
	assert.EqualValues(t, 1, c.RemainingObjects, "c.txt")
	assert.EqualValues(t, len("cargoship-test 1473 c, never changed\n"), c.RemainingBytes)
	// v2's one object, a.txt, is v3's a.txt: only its manifest goes.
	assert.Empty(t, closesOf(t, v2)[cargoconfig.StorageClassStandard], "nothing of v2's data is deleted")
	assert.Len(t, openEntriesOf(t, v2), 1)
	assert.Empty(t, closesOf(t, v3)[cargoconfig.StorageClassStandard])
	assertReconciled(t)
}

func TestScuttle_ClosesTheUploadsUnderItsPrefix(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1473 scuttle\n"})
	inside := e.uploadedIDWith(t, src, "sc", "--project", "p")
	nested := e.uploadedIDWith(t, src, "sc/deeper", "--project", "p")
	beside := e.uploadedIDWith(t, src, "sc-2024", "--project", "p") // "sc" is a whole path segment (#920)

	out, err := runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", "sc", "--force", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Budget store: closed 2 accrual entries of what was deleted")
	for _, id := range []string{inside, nested} {
		assert.Empty(t, openEntriesOf(t, id), id)
		closes := closesOf(t, id)[cargoconfig.StorageClassStandard]
		require.Len(t, closes, 1, id)
		assert.True(t, closes[0].Whole, id)
		assert.Equal(t, cost.CloseScuttle, closes[0].Reason, id)
	}
	assert.Len(t, openEntriesOf(t, beside), 1, "an upload beside the prefix stays open")
	assertReconciled(t)
}

func TestGhostshipPurge_ClosesTheWritersUploads(t *testing.T) {
	e := newUploadEmulator(t) // scuttle calls IAM too
	deletionStore(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1473 purge\n"})
	writerUpload := func(writer string) string {
		t.Helper()
		out, err := e.upload(t, src, "nas", "--project", "p", "--writer-id", writer)
		require.NoError(t, err, out)
		at := pipeline.WriterPrefix("nas", writer)
		for _, k := range e.keys(t, at) {
			if id, _, ok := manifest.UploadIDFromKey(manifest.UploadsPrefix(at), k); ok {
				return id
			}
		}
		require.FailNow(t, "the upload stored nothing", "under %s", at)
		return ""
	}
	own, other := writerUpload("w1"), writerUpload("w10")
	require.Equal(t, cost.UploadLocation(e.bucket, pipeline.WriterPrefix("nas", "w1")), openEntriesOf(t, own)[cargoconfig.StorageClassStandard].Location)

	out, err := runGhostship(t, "scuttle", "w1", "--purge-data", "s3://"+e.bucket+"/nas", "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Budget store: closed 1 accrual entry of what was deleted")
	assert.Empty(t, openEntriesOf(t, own))
	closes := closesOf(t, own)[cargoconfig.StorageClassStandard]
	require.Len(t, closes, 1)
	assert.True(t, closes[0].Whole)
	assert.Equal(t, cost.CloseScuttle, closes[0].Reason)
	assert.Len(t, openEntriesOf(t, other), 1, "another writer's upload stays open")
	assertReconciled(t)
}

// TestDeletions_RecordNothingWithoutABudgetStore: with no budget store, a
// delete neither lists for one nor creates one.
func TestDeletions_RecordNothingWithoutABudgetStore(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1473 no store\n"})
	out, err := e.upload(t, src, "none")
	require.NoError(t, err, out)
	require.False(t, budgetStoreExists())
	keys := e.keys(t, "none")
	id, _, ok := manifest.UploadIDFromKey(manifest.UploadsPrefix("none"), keys[0])
	require.True(t, ok)

	out, err = runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/none/uploads/"+id, "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "Budget store")
	assert.False(t, budgetStoreExists(), "a delete creates no budget store")
}
