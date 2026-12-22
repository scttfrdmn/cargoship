//go:build integration

package cmd

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestGhostshipScuttle_PurgeRefusesWhileARootedRootHoldsAnUploadsData pins
// #2141 (c) for `ghostship scuttle --purge-data`, against the emulator, in a
// versioned bucket, which the emulator needed before v0.136.0 to keep "/k" and
// "k" apart (#2142); it keeps them apart in any bucket now, as S3 does. Upload
// V, under writer w1's data prefix, has its manifest at <data>/uploads/<id>/,
// recording "/<data>", and its data under /<data>/uploads/<id>/, as a
// v0.44.0–v0.51.1 resume of a state a release before v0.44.0 saved for
// s3://b//<data> leaves it (rootUpload). The purge deleted the manifest, left
// the data billed with nothing naming it, closed the entry whole, and exited
// 0, as `cargoship scuttle` did. It refuses now, before the writer's IAM
// identity is revoked, naming the root and the objects there, and deletes
// nothing. #2141 (c) review, N4: it names the delete of the upload, which
// deletes its objects under both its roots and closes its entry whole, where
// the scuttle of the root it named recorded nothing. Then the purge goes on.
func TestGhostshipScuttle_PurgeRefusesWhileARootedRootHoldsAnUploadsData(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	deletionStore(t)
	base := fmt.Sprintf("purge-rooted-2141-%d", time.Now().UnixNano())
	data := pipeline.WriterPrefix(base, "w1")
	src := writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10), "b/c.txt": strings.Repeat("c", 32<<10)})
	id := e.uploadedIDWith(t, src, data, "--project", "p")
	rooted := e.rootUpload(t, data, id)
	manifests := e.keysUnder(t, data, id)
	require.NotEmpty(t, manifests)
	root := "/" + data + "/uploads/" + id + "/"
	url := "s3://" + e.bucket + "/" + data + "/uploads/" + id

	out, err := runGhostship(t, "scuttle", "w1", "--purge-data", "s3://"+e.bucket+"/"+base, "--yes", "--region", testRegion)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "refusing to purge s3://"+e.bucket+"/"+data+"/")
	assert.Contains(t, err.Error(), fmt.Sprintf("upload %s, whose manifest records the prefix %q", id, "/"+data))
	assert.Contains(t, err.Error(), "objects of it are under s3://"+e.bucket+"/"+root+" (")
	for _, k := range rooted {
		assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+k, "it names the objects")
	}
	assert.Contains(t, err.Error(), "Nothing was deleted, and the writer's IAM identity is still in place")
	assert.Contains(t, err.Error(), "cargoship delete "+url)
	assert.NotContains(t, err.Error(), "cargoship scuttle --bucket "+e.bucket+" --prefix "+root)
	assert.NotContains(t, out, "Revoked IAM identity", "it refuses before the identity is revoked")
	assert.Equal(t, manifests, e.keysUnder(t, data, id), "its manifest is kept")
	assert.ElementsMatch(t, rooted, e.keys(t, strings.TrimSuffix(root, "/")), "and its data")
	assert.Len(t, openEntriesOf(t, id), 1, "its entry stays open")

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.NoError(t, err, "the delete the refusal names:\n%s", out)
	assert.Empty(t, e.keys(t, strings.TrimSuffix(root, "/")), "its data is deleted")
	assert.Empty(t, openEntriesOf(t, id), "and its entry closed")
	out, err = runGhostship(t, "scuttle", "w1", "--purge-data", "s3://"+e.bucket+"/"+base, "--yes", "--region", testRegion)
	require.NoError(t, err, "then the purge:\n%s", out)
	assert.Empty(t, e.keysUnder(t, data, id))
}
