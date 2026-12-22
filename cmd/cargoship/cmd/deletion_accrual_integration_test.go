//go:build integration

package cmd

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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
	assert.Regexp(t, `Nothing to change( in the accrual ledger)?\.`, out, "the ledger holds what is stored (it names the ledger where a listing is recorded beside it)")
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

// TestPrune_ClosesWhatItDeletesThroughACompactedManifest: a prune deletes
// objects under the roots of versions an earlier prune deleted, through the
// compacted manifest of a version it prunes now (#1941 review, F2). v3,
// compacted by the first prune, names v1's c.txt; v4 changes c.txt, so the
// second prune deletes v1's c.txt, and v1 has nothing left. A delete of v4
// deletes what it names under v2's and v3's roots too.
func TestPrune_ClosesWhatItDeletesThroughACompactedManifest(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1941 a v1\n", "b.txt": "cargoship-test 1941 b v1\n",
		"c.txt": "cargoship-test 1941 c v1\n"})
	require.NoError(t, e.sync(t, src, "ds", "--project", "p"))
	touchFile(t, src, "a.txt", "cargoship-test 1941 a v2, longer\n", time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, "ds", "--project", "p"))
	touchFile(t, src, "b.txt", "cargoship-test 1941 b v3, longer still\n", time.Now().Add(2*time.Minute))
	require.NoError(t, e.sync(t, src, "ds", "--project", "p"))
	ms := e.manifestsUnder(t, "ds")
	require.Len(t, ms, 3)
	sort.Slice(ms, func(i, j int) bool { return ms[i].VersionOrdinal < ms[j].VersionOrdinal })
	v1, v2, v3 := ms[0].UploadID, ms[1].UploadID, ms[2].UploadID
	e.pruneKeepLast(t, "ds", ms[0].DatasetID, "1")
	require.Len(t, openEntriesOf(t, v1), 1, "v1's c.txt, which v3 names, is left")

	touchFile(t, src, "c.txt", "cargoship-test 1941 c v4, changed at last\n", time.Now().Add(3*time.Minute))
	require.NoError(t, e.sync(t, src, "ds", "--project", "p"))
	e.pruneKeepLast(t, "ds", ms[0].DatasetID, "1")
	assert.Empty(t, openEntriesOf(t, v1), "the prune of v3 deleted v1's c.txt, the last of v1")
	closes := closesOf(t, v1)[cargoconfig.StorageClassStandard]
	require.Len(t, closes, 2)
	assert.True(t, closes[1].Whole)
	assert.Equal(t, cost.ClosePrune, closes[1].Reason)
	assert.Len(t, openEntriesOf(t, v2), 1, "v4 names v2's a.txt")
	assert.Len(t, openEntriesOf(t, v3), 1, "v4 names v3's b.txt")
	assertReconciled(t)

	ms = e.manifestsUnder(t, "ds")
	require.Len(t, ms, 1)
	v4 := ms[0].UploadID
	// #2653: the roots of the versions prune deleted, whose files v4 names,
	// are quiet, as delete takes them only past orphanQuietPeriod.
	staleListing(t, nil)
	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/ds/uploads/"+v4, "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Budget store: closed 3 accrual entries of what was deleted")
	for _, id := range []string{v2, v3, v4} {
		assert.Empty(t, openEntriesOf(t, id), "the delete of v4 deleted what it named of %s", id)
	}
	assertReconciled(t)
}

// unlocatedUpload uploads src to prefix with args, recording nothing, and
// then records it in project p as releases before #1472 recorded uploads,
// with no location, and returns its ID. at is where its uploads/ is: prefix,
// or a writer's prefix under it. It makes the budget store, as deletionStore
// does.
func (e *uploadEmulator) unlocatedUpload(t *testing.T, src, prefix, at string, args ...string) string {
	t.Helper()
	useBudgetStore(t) // none yet: the upload records nothing
	out, err := e.upload(t, src, prefix, args...)
	require.NoError(t, err, out)
	require.False(t, budgetStoreExists())
	var id string
	for _, k := range e.keys(t, at) {
		if got, _, ok := manifest.UploadIDFromKey(manifest.UploadsPrefix(at), k); ok {
			id = got
		}
	}
	require.NotEmpty(t, id, "the upload stored something under %s", at)
	runBudgetCmd(t, "set", "p", "--volume", "1")
	recordUpload(t, "p", id, cargoconfig.StorageClassStandard, 1, 1)
	require.Empty(t, openEntriesOf(t, id)[cargoconfig.StorageClassStandard].Location)
	return id
}

// TestScuttle_ClosesAnUploadRecordedWithNoLocation: an entry recorded before
// #1472, with no location, is closed by a scuttle that deletes its upload
// (#1941 review, F1), as a delete closes it: by its upload ID, from the
// keys S3 confirmed deleted.
func TestScuttle_ClosesAnUploadRecordedWithNoLocation(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the table's prices
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1941 scuttle unlocated\n"})
	id := e.unlocatedUpload(t, src, "old", "old")

	out, err := runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", "old", "--force", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Budget store: closed 1 accrual entry of what was deleted")
	assert.Empty(t, openEntriesOf(t, id))
	closes := closesOf(t, id)[cargoconfig.StorageClassStandard]
	require.Len(t, closes, 1)
	assert.True(t, closes[0].Whole)
	assert.Equal(t, cost.CloseScuttle, closes[0].Reason)
	assertReconciled(t)
}

// TestGhostshipPurge_ClosesAnUploadRecordedWithNoLocation: the purge's
// counterpart of TestScuttle_ClosesAnUploadRecordedWithNoLocation.
func TestGhostshipPurge_ClosesAnUploadRecordedWithNoLocation(t *testing.T) {
	// The emulator answers scuttle's IAM calls too; the table's prices.
	e := newUploadEmulator(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1")
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1941 purge unlocated\n"})
	id := e.unlocatedUpload(t, src, "nas", pipeline.WriterPrefix("nas", "w1"), "--writer-id", "w1")

	out, err := runGhostship(t, "scuttle", "w1", "--purge-data", "s3://"+e.bucket+"/nas", "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Budget store: closed 1 accrual entry of what was deleted")
	assert.Empty(t, openEntriesOf(t, id))
	closes := closesOf(t, id)[cargoconfig.StorageClassStandard]
	require.Len(t, closes, 1)
	assert.True(t, closes[0].Whole)
	assert.Equal(t, cost.CloseScuttle, closes[0].Reason)
	assertReconciled(t)
}

// mirroredUpload records y, an upload under other/ recorded as releases
// before #1472 recorded uploads, with no location, and x, a direct upload to
// prefix in project p of a tree that holds a copy of y's root, as a backup
// of a local mirror of a bucket does: x stores
// <prefix>/uploads/<x>/files/uploads/<y>/f.txt (#1941 review r3, F1).
func (e *uploadEmulator) mirroredUpload(t *testing.T, prefix string) (x, y string) {
	t.Helper()
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the table's prices
	y = e.unlocatedUpload(t, writeSourceTree(t, map[string]string{"f.txt": "cargoship-test 1941 r3 y\n"}), "other", "other")
	src := writeSourceTree(t, map[string]string{"uploads/" + y + "/f.txt": "cargoship-test 1941 r3 a mirror of y\n"})
	x = e.uploadedIDWith(t, src, prefix, "--project", "p")
	require.Contains(t, e.keys(t, prefix), prefix+"/uploads/"+x+"/files/uploads/"+y+"/f.txt", "a direct upload")
	require.Len(t, openEntriesOf(t, x), 1)
	require.Len(t, openEntriesOf(t, y), 1)
	return x, y
}

// TestDeletions_AKeyUnderAnUploadsRootIsThatUploads: a key under x's root is
// x's object, whatever its name holds below it. A scuttle or a delete of x
// that deletes x's copy of y's root, uploads/<y>/ among x's files, closes x
// and leaves y, whose own objects are still stored, open (#1941 review r3,
// F1).
func TestDeletions_AKeyUnderAnUploadsRootIsThatUploads(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(e *uploadEmulator, x string) (string, error)
	}{
		{"scuttle", func(e *uploadEmulator, _ string) (string, error) {
			return runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", "sc", "--force", "--region", testRegion)
		}},
		{"delete", func(e *uploadEmulator, x string) (string, error) {
			return runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/sc/uploads/"+x, "--yes", "--region", testRegion)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			x, y := e.mirroredUpload(t, "sc")
			out, err := tc.run(e, x)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Budget store: closed 1 accrual entry of what was deleted")
			assert.Empty(t, openEntriesOf(t, x))
			assert.Len(t, openEntriesOf(t, y), 1, "y's own objects are stored under other/")
			assert.Empty(t, closesOf(t, y)[cargoconfig.StorageClassStandard])
			assert.NotEmpty(t, e.keys(t, "other"))
		})
	}
}

// TestScuttle_LeavesTheUploadACopyOfItsRootIsOf: x, an upload with no entry,
// holds a bare copy of y's root, x/uploads/<y>/f.txt, and a scuttle deletes
// it; y's own objects are still stored under other/, and its entry stays
// open (#1941 review r4):
//   - O1: x is an interrupted upload, its partial manifest all it stored, so
//     it is an upload by that, and the copy is x's object, not y's, which is
//     recorded with no location;
//   - N1: x stored no manifest at all, so the copy is taken for y's, but y's
//     entry is recorded under other/, and a deletion leaves an entry
//     recorded under another location.
func TestScuttle_LeavesTheUploadACopyOfItsRootIsOf(t *testing.T) {
	for _, tc := range []struct {
		name    string
		located bool
		x       string // what x stored but the copy, at its root
	}{
		{"an interrupted upload owns the copy", false, manifest.PartialManifestFileNameGZ},
		{"a located entry is left", true, "files/a.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"f.txt": "cargoship-test 1941 r4 y\n"})
			var y string
			if tc.located {
				deletionStore(t)
				y = e.uploadedIDWith(t, src, "other", "--project", "p")
				require.NotEmpty(t, openEntriesOf(t, y)[cargoconfig.StorageClassStandard].Location)
			} else {
				t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the table's prices
				y = e.unlocatedUpload(t, src, "other", "other")
			}
			const x = "20261205-0000a4a4"
			ctx := context.Background()
			for k, body := range map[string]string{
				manifest.UploadKey("sc", x, tc.x):                  "cargoship-test 1941 r4 x\n",
				manifest.UploadKey("sc", x, "uploads/"+y+"/f.txt"): "cargoship-test 1941 r4 a copy of y's root\n",
			} {
				_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k), Body: strings.NewReader(body)})
				require.NoError(t, err)
			}
			require.Len(t, openEntriesOf(t, y), 1)

			out, err := runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", "sc", "--force", "--region", testRegion)
			require.NoError(t, err, out)
			assert.Empty(t, e.keys(t, "sc"))
			assert.NotContains(t, out, "closed 1 accrual entry")
			assert.Len(t, openEntriesOf(t, y), 1, "y's own objects are stored under other/")
			assert.Empty(t, closesOf(t, y)[cargoconfig.StorageClassStandard])
			assert.NotEmpty(t, e.keys(t, "other"))
		})
	}
}

// TestDeletions_AnUploadUnderAPrefixNamedUploads: a prefix may hold a
// segment named uploads (uploads/2024/), which isn't an upload's root, so a
// key's first uploads/<id>/ isn't always its upload's: a scuttle or a delete
// of x under uploads/2024 closes x (#1941 review r3, F1).
func TestDeletions_AnUploadUnderAPrefixNamedUploads(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(e *uploadEmulator, x string) (string, error)
	}{
		{"scuttle", func(e *uploadEmulator, _ string) (string, error) {
			return runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", "uploads/2024", "--force", "--region", testRegion)
		}},
		{"delete", func(e *uploadEmulator, x string) (string, error) {
			return runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/uploads/2024/uploads/"+x, "--yes", "--region", testRegion)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			deletionStore(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1941 r3 uploads/2024\n"})
			x := e.uploadedIDWith(t, src, "uploads/2024", "--project", "p")
			require.Len(t, openEntriesOf(t, x), 1)
			out, err := tc.run(e, x)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Budget store: closed 1 accrual entry of what was deleted")
			assert.Empty(t, openEntriesOf(t, x))
			assertReconciled(t)
		})
	}
}

// TestDelete_WarnsOfTheBudgetsItsEarlyDeletionTakesOver: a delete whose
// early deletion takes the project's cost budget, and the global one, over
// their limits says so, naming each, its limit and the total it is at; and
// deletes all the same (#1941 review, Q1). Enforcement is #1475's.
func TestDelete_WarnsOfTheBudgetsItsEarlyDeletionTakesOver(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	src := writeSourceTree(t, map[string]string{"a.bin": strings.Repeat("cargoship-test 1941 budget ", 4<<20/27)})
	id := e.uploadedIDWith(t, src, "over", "--project", "p", "--storage-class", "STANDARD_IA")
	accrued := func() float64 {
		t.Helper()
		mgr, err := loadCostManager(context.Background())
		require.NoError(t, err)
		st, err := mgr.GetProjectBudgetStatus("p")
		require.NoError(t, err)
		require.NotNil(t, st.WindowAccrued)
		return st.WindowAccrued.NetCost
	}
	// Each limit is a little over what the window has accrued (the upload's
	// PUTs): $0.00001 over, where 4 MiB of STANDARD_IA deleted at once books
	// about $0.00005.
	limit := math.Ceil((accrued()+0.00001)*1e6) / 1e6
	runBudgetCmd(t, "set", "p", "--cost", fmt.Sprintf("%.6f", limit))
	runBudgetCmd(t, "set", "--global", "--cost", fmt.Sprintf("%.6f", limit))

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/over/uploads/"+id, "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Empty(t, openEntriesOf(t, id), "deleted and closed all the same")
	assert.Contains(t, out, fmt.Sprintf(`takes project "p"'s cost budget of %s over: `, dollars(limit)))
	assert.Contains(t, out, fmt.Sprintf("takes the global cost budget of %s over: ", dollars(limit)))
	assert.Contains(t, out, dollars(accrued())+" accrued in its window", "the total budget status gives")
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
