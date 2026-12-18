//go:build integration

package cmd

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
