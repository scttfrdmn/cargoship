package cmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestIncrementalParentDataError: an `upload --incremental` refuses a version
// missing data objects of its own as sync does (#1638), said of the upload
// (#1746).
func TestIncrementalParentDataError(t *testing.T) {
	const parent = "20261206-00000000000000b2"
	own := "uploads/" + parent + "/"
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: parent, Bucket: "b", Prefix: "p",
		Files: []manifest.FileEntry{{Path: "a.txt", S3Key: own + "files/a.txt"}, {Path: "b.txt", S3Key: own + "files/b.txt"}}}
	p := &syncParent{bucket: "b", prefix: "p", uploadID: parent, objects: map[string]string{"p/" + own + "files/a.txt": `"etag"`}}

	err := checkIncrementalParentData(p, m)
	var lost *parentDataLostError
	require.True(t, errors.As(err, &lost), "%v", err)
	assert.Equal(t, []string{"p/" + own + "files/b.txt"}, lost.lost)
	assert.Contains(t, err.Error(), "upload "+parent+", the version this upload builds on (--prev-manifest)")
	assert.Contains(t, err.Error(), "missing 1 of the 2 data objects")
	assert.Contains(t, err.Error(), "nothing was uploaded")
	assert.Contains(t, err.Error(), "cargoship delete s3://b/"+manifest.UploadsPrefix("p")+parent+"`")
	assert.Contains(t, err.Error(), "without --incremental")
	assert.NotContains(t, err.Error(), "sync", "it is said of the upload")
	assert.Equal(t, ExitError, ExitCode(err))

	p.objects["p/"+own+"files/b.txt"] = `"etag"`
	assert.NoError(t, checkIncrementalParentData(p, m), "every object is stored")
	assert.NoError(t, checkIncrementalParentData(nil, m), "a role that can't list has no snapshot to check against")
}
