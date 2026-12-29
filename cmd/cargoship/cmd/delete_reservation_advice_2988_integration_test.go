//go:build integration

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestDeleteDryRun_SaysWhatTheReservationAdviceQuotes pins #2988 review,
// round 2: the delete advice of a left reservation (cost.DeleteWaysText)
// tells a completed upload, which isn't to be deleted, by what delete's dry
// run says it read, and the release by what it says once nothing is
// stored. It took any failure of `cargoship list` for an upload that didn't
// complete, as an encrypted manifest read without its key, or a denied
// read, fails it too. Each line it quotes is the dry run's own.
func TestDeleteDryRun_SaysWhatTheReservationAdviceQuotes(t *testing.T) {
	e := newUploadEmulator(t)
	ways := func(id string) string {
		return cost.DeleteWaysText(cost.GateReservation{UploadID: id, ID: "r1", Project: "p", Location: "s3://" + e.bucket + "/x"}, true)
	}
	dryRun := func(t *testing.T, url string) (string, error) {
		t.Helper()
		out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
		t.Log(out)
		return out, err
	}
	says := func(t *testing.T, out, id, quote string) {
		t.Helper()
		assert.Contains(t, out, quote)
		assert.Contains(t, ways(id), "`"+quote+"`", "the advice quotes it")
	}

	done, _ := e.uploadChunked(t, "advice2988done")
	out, err := dryRun(t, "s3://"+e.bucket+"/advice2988done/uploads/"+done.UploadID)
	require.NoError(t, err, out)
	says(t, out, done.UploadID, "Will delete upload: "+done.UploadID)
	assert.NotContains(t, out, "Will delete interrupted upload:")
	assert.NotContains(t, out, "Will delete upload with no manifest:")

	cut, _ := e.uploadChunked(t, "advice2988cut")
	cutURL := e.interruptUpload(t, "advice2988cut", cut.UploadID)
	out, err = dryRun(t, cutURL)
	require.Error(t, err, "one written to just now may still be storing")
	says(t, out, cut.UploadID, "⛔ This delete would be REFUSED")
	says(t, out, cut.UploadID, "Will delete interrupted upload: "+cut.UploadID)

	orphan, _ := e.uploadChunked(t, "advice2988orphan")
	orphanURL := e.orphanUpload(t, "advice2988orphan", orphan.UploadID)
	staleListing(t, nil) // each written long ago
	out, err = dryRun(t, cutURL)
	require.NoError(t, err, out)
	says(t, out, cut.UploadID, "Will delete interrupted upload: "+cut.UploadID)
	out, err = dryRun(t, orphanURL)
	require.NoError(t, err, out)
	says(t, out, orphan.UploadID, "Will delete upload with no manifest: "+orphan.UploadID)

	out, err = runOut(t, NewDeleteCmd(), orphanURL, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	_, err = dryRun(t, orphanURL)
	require.Error(t, err)
	says(t, err.Error(), orphan.UploadID, "nothing else is stored under its uploads/"+orphan.UploadID+"/; check the upload ID and "+
		"the prefix")
}
