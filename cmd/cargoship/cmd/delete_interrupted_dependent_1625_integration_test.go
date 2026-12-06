//go:build integration

package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDelete_RefusesTheParentOfAnInterruptedVersion pins #1625's delete half:
// delete's dependents check read final manifests only, so it deleted v1 while
// an interrupted incremental v2, whose partial manifest chains through v1,
// waited to be resumed. The resume then finished v2 on a parent that was gone.
// The partial manifest of an interrupted upload is a dependent now, as a
// final one is: delete refuses, and --allow-dependents overrides.
func TestDelete_RefusesTheParentOfAnInterruptedVersion(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1625 a\n", "b.txt": "cargoship-test 1625 b\n"})
	const prefix = "interrupted-parent-1625"

	_, err := e.upload(t, src, prefix)
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	prev1 := e.prevManifestFile(t, prefix, v1)
	touchFile(t, src, "a.txt", "cargoship-test 1625 a, version two\n", time.Now().Add(-time.Hour))
	out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", prev1)
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, prefix, v1)
	e.interruptUpload(t, prefix, v2)
	staleListing(t, nil)

	v1URL := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v1
	v1Manifest := manifest.UploadKey(prefix, v1, manifest.ManifestFileNameGZ)
	out, err = runOut(t, NewDeleteCmd(), v1URL, "--region", testRegion, "--yes")
	require.Error(t, err, "delete removed the parent of an interrupted version:\n%s", out)
	assert.Contains(t, err.Error(), v2, "the refusal names the interrupted version")
	assert.Contains(t, err.Error(), "--allow-dependents")
	assert.Contains(t, out, "interrupted", "and says it is an interrupted upload:\n%s", out)
	assert.Contains(t, e.keys(t, prefix), v1Manifest, "v1 is kept")

	out, err = runOut(t, NewDeleteCmd(), v1URL, "--region", testRegion, "--yes", "--dry-run")
	require.Error(t, err, "a dry run reports the refusal too:\n%s", out)
	assert.Contains(t, out, "would be REFUSED")
	assert.Contains(t, out, v2)

	out, err = runOut(t, NewDeleteCmd(), v1URL, "--region", testRegion, "--yes", "--allow-dependents")
	require.NoError(t, err, out)
	assert.NotContains(t, e.keys(t, prefix), v1Manifest, "--allow-dependents deletes it anyway")
}

// TestDelete_AnUnreadablePartialManifestIsUnreadable: a partial manifest
// that can't be read could be an interrupted version of the upload being
// deleted, so it refuses the delete as an unreadable final manifest does
// (#919), and --allow-unreadable overrides it.
func TestDelete_AnUnreadablePartialManifestIsUnreadable(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "unreadable-partial-1625"
	m, _ := e.uploadChunked(t, prefix)
	const other = "20261205-0123456789abcdef"
	e.putObject(t, prefix+"/uploads/"+other+"/"+manifest.PartialManifestFileNameGZ, "cargoship-test 1625 not a manifest")
	staleListing(t, nil)

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m.UploadID
	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), other)
	assert.Contains(t, err.Error(), "--allow-unreadable")

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--allow-unreadable")
	require.NoError(t, err, out)
	assert.NotContains(t, e.keys(t, prefix), manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ))
}
