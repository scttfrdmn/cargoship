//go:build integration

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDelete_SaysAMergedFileARefusedReadLeavesIsNotRead pins what delete
// says of the files a prune before v0.52.0 merged into the version it
// compacted, here the head, under the prefix as path.Join cleaned it, when a dataset stored
// at that prefix may own it (#2689). A read refuses the file and resolves
// it under the prefix as typed, where nothing was stored, so delete counted
// it "Already gone", while it is stored where its upload stored it and
// delete keeps it. It says the files aren't read, and why. Only
// --allow-outside-objects gets that far: without it, delete refuses the
// version (#2653).
func TestDelete_SaysAMergedFileARefusedReadLeavesIsNotRead(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedFixture2689(t, cleanedCompactedHead2689)
	src := writeSourceTree(t, map[string]string{"other.txt": "cargoship-test 2689 the dataset at archives/dataset\n"})
	other := e.uploadedIDWith(t, src, "archives/dataset", "--force-direct-upload")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + ids[2]

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run", "--allow-outside-objects")
	t.Logf("delete --dry-run:\n%s", out)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "Already gone", "the file is stored, where the read refuses it")
	assert.Contains(t, out, "Not read:         2 file(s) the manifest names that a read refuses, left where they are stored: ")
	assert.Contains(t, out, "an upload's manifest is stored at s3://"+e.bucket+"/archives/dataset/uploads/"+other+"/manifest")

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--allow-outside-objects")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Not read:         2 file(s)")
	keys := e.keys(t, "archives")
	assert.Contains(t, keys, "archives/dataset/uploads/"+ids[0]+"/files/data.bin", "left where it is stored")
	assert.Contains(t, keys, "archives/dataset/uploads/"+ids[1]+"/files/notes.txt", "left where it is stored")
}
