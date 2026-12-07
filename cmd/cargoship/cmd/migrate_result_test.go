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

// TestMigrateDisplayResult_ShardsAreTheChunksShards pins the #1798 review's
// N3 and d9: migrate printed "shard-0 through shard-N" for N+1 =
// --shard-count, whatever the upload made. It prints the shards the chunks
// are in.
func TestMigrateDisplayResult_ShardsAreTheChunksShards(t *testing.T) {
	tests := []struct {
		ids  []int
		want string
	}{
		{nil, "  Shards:   none (no chunks)\n"},
		{[]int{0}, "  Shards:   1 (shard-0)\n"},
		{[]int{0, 1, 2}, "  Shards:   3 (shard-0 through shard-2)\n"},
		{[]int{1, 4}, "  Shards:   2 (shard-1, shard-4)\n"},
	}
	for _, tt := range tests {
		res := &migration.MigrateResult{Success: true, UploadID: "u1", ShardsCreated: len(tt.ids), ShardIDs: tt.ids}
		out := captureStdout(t, func() { displayResult(res, "s3://b/old.tar.gz", "s3://b/new") })
		assert.Contains(t, out, tt.want, "shards %v", tt.ids)
	}
}

// TestFleetCheckError: one monitor pass fails when a writer is stale (#1045)
// or unhealthy (#1420), no writer was found (#1421), or an alert or budget
// check failed.
func TestFleetCheckError(t *testing.T) {
	assert.NoError(t, fleetCheckError(fleetPass{writers: 3}, nil))
	for name, err := range map[string]error{
		"stale":        fleetCheckError(fleetPass{writers: 3, stale: 1}, nil),
		"unhealthy":    fleetCheckError(fleetPass{writers: 3, unhealthy: 1}, nil),
		"empty":        fleetCheckError(fleetPass{empty: true}, nil),
		"alert failed": fleetCheckError(fleetPass{writers: 3, stale: 1, alertFailures: 1}, nil),
		"budget":       fleetCheckError(fleetPass{writers: 3}, assert.AnError),
	} {
		assert.Error(t, err, name)
	}
	assert.Contains(t, fleetCheckError(fleetPass{writers: 5, stale: 2, alertFailures: 1}, nil).Error(),
		"2 of 5 writer(s) stale; 1 stale-writer alert(s) failed to send")
	assert.EqualError(t, fleetCheckError(fleetPass{writers: 3, unhealthy: 1}, nil), "fleet check: 1 of 3 writer(s) unhealthy")
	assert.Contains(t, fleetCheckError(fleetPass{empty: true}, nil).Error(), "no writers found (pass --allow-empty")
	// Not worded like a usage error, which would exit 2 (exitcode.go usagePatterns).
	assert.Equal(t, ExitError, ExitCode(fleetCheckError(fleetPass{empty: true}, nil)))
}
