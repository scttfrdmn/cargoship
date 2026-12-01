package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/migration"
)

// TestMigrateDisplayResult_NoSuccessBannerOnFailure pins #1045: migrate
// printed "✅ Migration Complete!" before it checked Success, so a migration
// that kept the original (a refused --delete-original) announced success and
// then exited 1.
func TestMigrateDisplayResult_NoSuccessBannerOnFailure(t *testing.T) {
	failed := &migration.MigrateResult{Success: false, OriginalDeleteRefused: "1 symlink can't be stored"}
	out := captureStdout(t, func() { displayResult(failed, "s3://b/old.tar.gz", "s3://b/new") })
	assert.NotContains(t, out, "Migration Complete!")
	assert.Contains(t, out, "incomplete")

	ok := &migration.MigrateResult{Success: true}
	out = captureStdout(t, func() { displayResult(ok, "s3://b/old.tar.gz", "s3://b/new") })
	assert.Contains(t, out, "Migration Complete!")
}

// TestMigrateDisplayResult_NextStepsNameTheUpload: the next steps passed the
// manifest object's URL (…/uploads/<id>/manifest.json.gz) to verify, list and
// download, which parse it as upload ID "<id>/manifest.json.gz".
func TestMigrateDisplayResult_NextStepsNameTheUpload(t *testing.T) {
	res := &migration.MigrateResult{Success: true, UploadID: "u1", ShardsCreated: 4,
		ManifestLocation: "s3://b/new/uploads/u1/manifest.json.gz"}
	out := captureStdout(t, func() { displayResult(res, "s3://b/old.tar.gz", "s3://b/new") })
	for _, verb := range []string{"verify", "list", "download"} {
		assert.Contains(t, out, "cargoship "+verb+" s3://b/new/uploads/u1", "the %s step must name the upload", verb)
		assert.NotContains(t, out, "cargoship "+verb+" s3://b/new/uploads/u1/manifest", "the %s step names the manifest object", verb)
	}
	root := &migration.MigrateResult{Success: true, UploadID: "u1", ShardsCreated: 4}
	out = captureStdout(t, func() { displayResult(root, "s3://b/old.tar.gz", "s3://b") })
	assert.Contains(t, out, "s3://b/uploads/u1", "a bucket-root destination")
	assert.NotContains(t, out, "s3://b//uploads", "a bucket-root destination")
}

// TestFleetCheckError: one monitor pass fails when a writer is stale or an
// alert or budget check failed (#1045).
func TestFleetCheckError(t *testing.T) {
	assert.NoError(t, fleetCheckError(0, 3, 0, nil))
	for name, err := range map[string]error{
		"stale":        fleetCheckError(1, 3, 0, nil),
		"alert failed": fleetCheckError(1, 3, 1, nil),
		"budget":       fleetCheckError(0, 3, 0, assert.AnError),
	} {
		assert.Error(t, err, name)
	}
	assert.Contains(t, fleetCheckError(2, 5, 1, nil).Error(), "2 of 5 writer(s) stale; 1 stale-writer alert(s) failed to send")
}
