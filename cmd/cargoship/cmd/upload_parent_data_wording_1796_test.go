package cmd

import (
	"errors"
	"strings"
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
// revert to "Finish the delete with …" passed every test. #1802: the two
// forms judged by the --prev-manifest file, which may predate a rebalance,
// say it only of a delete the user ran, and not to run it otherwise.
func TestParentDataLost_EveryFormSaysTheCausesAndTheDeleteOneWay(t *testing.T) {
	parent, m, p := parentData1746()
	var lost *parentDataLostError
	require.True(t, errors.As(p.checkData(m), &lost))
	const id = "20261206-00000000000000c3"
	const causes = "A `cargoship delete` interrupted before it removed the manifest leaves a version so, as does " +
		"removing its objects outside CargoShip."
	const fileCauses = "so a copy saved before it names chunks that are gone. A `cargoship delete` interrupted before " +
		"it removed the manifest leaves the version itself without them, as does removing its objects outside CargoShip."
	ifInterrupted := "if a delete of upload " + parent + " was interrupted, finish it with `cargoship delete s3://b/p/uploads/" +
		parent + "`"
	// The file may predate a rebalance of a healthy version (#1802).
	ran := "you ran `cargoship delete` of upload " + parent + " and it was interrupted, finish it with " +
		"`cargoship delete s3://b/p/uploads/" + parent + "`"
	const ranOnly = "Don't run it otherwise: the version may be healthy, and only rebalanced since this file was saved"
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
		// too, and nothing was deleted (TestCheckIncrementalParentData_...).
		// #1802: the causes are said of the version, not the file, both
		// name the version's delete only to finish one the user ran, and not
		// otherwise, and the resume says the way on, as its other form does.
		{"resume, its manifest unread", resumed(&incrementalParentDataError{role: parentRole{resumed: id}, lost: lost,
			unread: denied}), "`. Then, if " + ran + ": while", false},
		{"upload, its manifest unread", (&incrementalParentDataError{lost: lost, unread: denied}).Error(),
			"store every file. If " + ran + ". " + ranOnly, false},
		{"a rewritten version's lost objects", rewriteLostWarning(syncRunParams{bucket: "b", prefix: "p"},
			manifestcache.Rewrite{UploadID: parent, At: time.Unix(0, 0), Objects: []string{lost.lost[0], "x"}}, lost.lost,
			false),
			"so this cycle uploads every file again as a full version of the dataset instead of chaining to it. If " +
				ifInterrupted[3:], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Log(tc.msg)
			if tc.causes {
				assert.Contains(t, tc.msg, causes, "both causes, in one wording")
			} else {
				assert.Contains(t, tc.msg, fileCauses, "both causes, said of the version, not the file")
				assert.NotContains(t, tc.msg, "leaves a version so", "after the copy, that reads as the copy")
				assert.Contains(t, tc.msg, ranOnly, "the delete only of one the user ran")
				assert.NotContains(t, tc.msg, ifInterrupted[3:], "an interrupted delete is one the user ran")
			}
			if tc.delete != "" {
				assert.Contains(t, tc.msg, tc.delete, "the delete, said only as what to run if one was interrupted")
			}
			assert.NotContains(t, tc.msg, "Finish the delete", "a delete isn't said to have happened")
			assert.NotContains(t, tc.msg, "a delete of it was interrupted", "the version is named, as when two uploads are")
		})
	}

	// #1802: the resume's file form ends with the way on, as its other form does.
	role := parentRole{resumed: id}
	assert.True(t, strings.HasSuffix(resumed(&incrementalParentDataError{role: role, lost: lost, unread: denied}),
		role.remedy()), "it says what to run once the deletes are done")
}

// TestRewriteLostWarning_AnAncestorsDelete pins #1802 item 4: a delete of a
// version other versions build on is refused, naming them, so the delete a
// warning prints for such an ancestor, if one was interrupted, says so and
// what to do about them. It never offers --allow-dependents without saying
// that it makes each upload the refusal names unrestorable. The parent's
// form is as before: no version builds on it.
func TestRewriteLostWarning_AnAncestorsDelete(t *testing.T) {
	const x = "20261206-00000000000000a1"
	p := syncRunParams{bucket: "b", prefix: "p"}
	r := manifestcache.Rewrite{UploadID: x, At: time.Unix(0, 0), Objects: []string{"p/uploads/" + x + "/k", "x"}}
	gone := []string{"p/uploads/" + x + "/k"}
	del := "`cargoship delete s3://b/p/uploads/" + x + "`"
	const consequence = "--allow-dependents only once you accept that it makes each upload its refusal names unrestorable"

	ancestor := rewriteLostWarning(p, r, gone, true)
	t.Log(ancestor)
	for _, s := range []string{
		"If a delete of upload " + x + " was interrupted, " + del + " refuses while versions build on upload " + x +
			", and names them.",
		"They chain through its objects that are gone, so they may not fully restore now, and this cycle's full " +
			"version doesn't build on them.",
		"Check them (`cargoship verify --deep`, or restore one), then delete those you don't need, the furthest " +
			"down the chain first (a delete refuses one another version builds on, and names it), and upload " + x +
			" last.",
		"Pass " + consequence,
	} {
		assert.Contains(t, ancestor, s)
	}
	assert.Equal(t, strings.Count(ancestor, "--allow-dependents"), strings.Count(ancestor, consequence),
		"--allow-dependents only with what it does")
	assert.NotContains(t, ancestor, "finish it with", "the delete is refused as it is")

	parent := rewriteLostWarning(p, r, gone, false)
	assert.Contains(t, parent, "If a delete of upload "+x+" was interrupted, finish it with "+del)
	assert.NotContains(t, parent, "--allow-dependents")
}
