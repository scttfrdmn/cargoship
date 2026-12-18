//go:build integration

package cmd

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestDelete_ARootedUploadStoppedPartwayRecordsWhatItDeleted pins #2141
// (a) against the emulator. Upload V's manifest at p/uploads/<id>/ records
// "/p", and its data is under /p/uploads/<id>/, as a v0.44.0–v0.51.1 resume
// of a state a release before v0.44.0 saved for s3://b//p leaves it
// (rootUpload). delete deletes its objects there (#2141), and S3 refuses
// one, so the manifest is kept. The deletion's record listed only
// p/uploads/<id>/, found the manifest before and after, and nothing deleted,
// so it recorded nothing, and the entry stood for the deleted object too,
// which errs high. It lists the rooted root with the others now, and closes
// what was deleted, the entry left open on the object S3 refused.
func TestDelete_ARootedUploadStoppedPartwayRecordsWhatItDeleted(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	deletionStore(t)
	prefix := fmt.Sprintf("delete-rooted-record-2141-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10), "b/c.txt": strings.Repeat("c", 32<<10)})
	id := e.uploadedIDWith(t, src, prefix, "--project", "p")
	require.Len(t, openEntriesOf(t, id), 1)
	rooted := e.rootUpload(t, prefix, id)
	require.Len(t, rooted, 2, "two data objects, one to refuse")
	pd := newPartialDeleteEndpoint(t, e, "/never-put-2141", map[string]string{rooted[0]: "AccessDenied"})

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--yes")
	require.Error(t, err, "S3 refused %s:\n%s", rooted[0], out)
	t.Log(out)
	require.Equal(t, []string{rooted[0]}, pd.refused)
	require.Contains(t, pd.deleted, rooted[1])

	entries := accrualEntryOf(t, id)
	require.Len(t, entries, 1)
	require.Len(t, entries[0].Closes, 1, "the deletion of %s is recorded: %+v", rooted[1], entries[0].Closes)
	c := entries[0].Closes[0]
	assert.False(t, c.Whole, "%s is still stored", rooted[0])
	assert.Equal(t, int64(1), c.RemainingObjects, "what is left is the object S3 refused")
	assert.Len(t, openEntriesOf(t, id), 1, "the entry stays open on it")
}

// TestDelete_ADatasetThisBuildWroteRecordsItsDeletionListingNothingRooted
// guards #2141 (a)'s narrowing: the deletion's record lists the rooted
// roots only of an upload held rooted, so a delete of one a v0.52.0+ build
// stored, by a role whose policy covers only p/*, records it closed whole,
// and lists nothing under /p/.
func TestDelete_ADatasetThisBuildWroteRecordsItsDeletionListingNothingRooted(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	deletionStore(t)
	prefix := fmt.Sprintf("delete-record-2141-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10), "b/c.txt": strings.Repeat("c", 32<<10)})
	id := e.uploadedIDWith(t, src, prefix, "--project", "p")
	require.Len(t, openEntriesOf(t, id), 1)
	denied := rootedListEndpoint2141(t)

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deletion complete!")
	assert.Empty(t, openEntriesOf(t, id), "the deletion closes its entry whole")
	assert.Zero(t, denied.Load(), "a listing under /%s/", prefix)
}

// TestDelete_ARootedUploadInV0431sOwnLayoutRecordsItsDeletion pins the #2583
// review, I1, against the emulator. A release before v0.44.0 stored a direct
// upload to s3://b//x//y with its manifest under /x//y/uploads/<id>/ and its
// files under /x/y/uploads/<id>/ (rootedCleaned2143), nothing under
// x//y/uploads/<id>/. The deletion's record listed only the upload's roots
// under x//y, found nothing of it there before the deletion, and recorded
// nothing, with no word, though delete deleted all of it: the entry went on
// accruing for what was gone, which errs high. It lists both rooted roots
// now, and closes the entry whole.
func TestDelete_ARootedUploadInV0431sOwnLayoutRecordsItsDeletion(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	deletionStore(t)
	id := e.uploadedIDWith(t, writeSourceTree(t, files2143), "x//y", "--force-direct-upload", "--project", "p")
	require.Len(t, openEntriesOf(t, id), 1)
	e.rootedCleaned2143(t, id, false)
	require.Empty(t, e.keys(t, "x//y/uploads/"+id), "nothing of it is under x//y/uploads/<id>/")

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x//y/uploads/"+id, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	t.Log(out)
	assert.Contains(t, out, "Deletion complete!")
	assert.Empty(t, e.state2143(t), "the upload is deleted whole")
	assert.Contains(t, out, "Budget store: closed 1 accrual entry of what was deleted")
	entries := accrualEntryOf(t, id)
	require.Len(t, entries, 1)
	require.Len(t, entries[0].Closes, 1, "the deletion is recorded")
	assert.True(t, entries[0].Closes[0].Whole)
	assert.Equal(t, cost.CloseDelete, entries[0].Closes[0].Reason)
	assert.Empty(t, openEntriesOf(t, id), "the entry is closed whole")
}

// TestDelete_ARootedUploadsFileNamedLikeAManifestIsCountedAsData pins the
// #2583 review, N2, against the emulator. A release before v0.44.0 stored a
// direct upload's files at /x/uploads/<id>/<path> (v043DirectResumed2472),
// so a source file named manifest.json at the top of its tree is at
// /x/uploads/<id>/manifest.json. delete takes it for the upload's file (the
// #2472 review, I2), but the deletion's record judged it by its name, a
// manifest's, so when S3 refused that one file, the record found no data of
// the upload left and closed the entry whole while S3 bills the file, which
// errs low. It is counted as data now, and the entry stays open on it.
func TestDelete_ARootedUploadsFileNamedLikeAManifestIsCountedAsData(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	deletionStore(t)
	src := writeSourceTree(t, map[string]string{"manifest.json": "cargoship-test 2583 {\"name\": \"app\"}\n",
		"d/b.txt": "cargoship-test 2583 b\n"})
	id := e.uploadedIDWith(t, src, "x", "--force-direct-upload", "--project", "p")
	require.Len(t, openEntriesOf(t, id), 1)
	e.v043DirectResumed2472(t, "x", id)
	file := "/x/uploads/" + id + "/manifest.json"
	require.Contains(t, e.keys(t, "/x/uploads/"+id), file)
	pd := newPartialDeleteEndpoint(t, e, "/never-put-2583", map[string]string{file: "AccessDenied"})

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+id, "--region", testRegion, "--yes")
	require.Error(t, err, "S3 refused %s:\n%s", file, out)
	t.Log(out)
	require.Equal(t, []string{file}, pd.refused)
	require.Contains(t, pd.deleted, "/x/uploads/"+id+"/d/b.txt")

	entries := accrualEntryOf(t, id)
	require.Len(t, entries, 1)
	require.Len(t, entries[0].Closes, 1, "the deletion of d/b.txt is recorded: %+v", entries[0].Closes)
	c := entries[0].Closes[0]
	assert.False(t, c.Whole, "%s, a file of the upload's, is still stored", file)
	assert.Equal(t, int64(1), c.RemainingObjects, "what is left is the file S3 refused")
	assert.Len(t, openEntriesOf(t, id), 1, "the entry stays open on it")
}
