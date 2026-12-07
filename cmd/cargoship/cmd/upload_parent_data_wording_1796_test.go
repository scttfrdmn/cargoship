package cmd

import (
	"errors"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestParentDataLost_EveryFormSaysTheCausesAndTheDeleteOneWay pins #1796
// item 2, and #1758's round 5: every refusal and warning about a version
// missing data objects of its own, sync's, the cache's, an incremental
// upload's and a resume's, names both causes, an interrupted delete and a
// removal outside CargoShip, and says to finish a delete of the version only
// if one was interrupted, in one wording. The upload's form was unpinned: a
// revert to "Finish the delete with …" passed every test.
func TestParentDataLost_EveryFormSaysTheCausesAndTheDeleteOneWay(t *testing.T) {
	parent, m, p := parentData1746()
	var lost *parentDataLostError
	require.True(t, errors.As(p.checkData(m), &lost))
	const id = "20261206-00000000000000c3"
	const causes = "A `cargoship delete` interrupted before it removed the manifest leaves a version so, as does " +
		"removing its objects outside CargoShip."
	ifInterrupted := "if a delete of upload " + parent + " was interrupted, finish it with `cargoship delete s3://b/p/uploads/" +
		parent + "`"
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "cargoship-test 1796"}
	resumed := func(e *incrementalParentDataError) string {
		return resumeParentRefusal(&resume.UploadState{UploadID: id, Bucket: "b", Prefix: "p"}, e).Error()
	}

	for _, tc := range []struct {
		name, msg, delete string
		causes            bool
	}{
		{"sync", lost.Error(), "If " + ifInterrupted[3:] + " and sync again", true},
		{"cache warning", lost.cacheWarning(), "If " + ifInterrupted[3:], true},
		{"upload", (&incrementalParentDataError{lost: lost}).Error(), "If " + ifInterrupted[3:] + ". Then upload again", true},
		{"resume", resumed(&incrementalParentDataError{role: parentRole{resumed: id}, lost: lost}),
			"first. Then, " + ifInterrupted + ": while", true},
		// The --prev-manifest file was judged, so a rebalance is a cause
		// too, and nothing was deleted: the resume names the version's
		// delete, the upload doesn't (TestCheckIncrementalParentData_...).
		{"resume, its manifest unread", resumed(&incrementalParentDataError{role: parentRole{resumed: id}, lost: lost,
			unread: denied}), "`, then, " + ifInterrupted, true},
		{"upload, its manifest unread", (&incrementalParentDataError{lost: lost, unread: denied}).Error(), "", true},
		{"a rewritten version's lost objects", rewriteLostWarning(syncRunParams{bucket: "b", prefix: "p"},
			manifestcache.Rewrite{UploadID: parent, At: time.Unix(0, 0), Objects: []string{lost.lost[0], "x"}}, lost.lost),
			"so this cycle uploads every file again as a full version of the dataset instead of chaining to it. If " +
				ifInterrupted[3:], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Log(tc.msg)
			if tc.causes {
				assert.Contains(t, tc.msg, causes, "both causes, in one wording")
			}
			if tc.delete != "" {
				assert.Contains(t, tc.msg, tc.delete, "the delete, said only as what to run if one was interrupted")
			}
			assert.NotContains(t, tc.msg, "Finish the delete", "a delete isn't said to have happened")
			assert.NotContains(t, tc.msg, "a delete of it was interrupted", "the version is named, as when two uploads are")
		})
	}
}
