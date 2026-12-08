//go:build integration && unix

package cmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_ABalanceOfTheParentIsSaidAsOne pins #1848's item 3. A `cargoship
// balance --execute` of the version an interrupted `upload --incremental`
// builds on, between the interruption and the resume, stores the files it
// moves in new chunks under the version's root and rewrites its manifest,
// and deletes the chunks it vacated. The resume refused, rightly, but said
// the version "lost N of its M objects (a delete removes them before the
// manifest)", which pointed at a delete, or, with nothing vacated, that it
// "was rewritten (as a dataset prune compacts a version)". It says it was a
// balance now (TestSyncParentCompare_SaysABalance has each wording).
func TestResume_ABalanceOfTheParentIsSaidAsOne(t *testing.T) {
	e := newUploadEmulator(t)
	v := newTwoVersions(t, e, "resume-parent-1848-balance")
	rewriteVersion(t, v.src, "v3")
	prev := e.prevManifestFile(t, v.prefix, v.parent)
	id := e.interruptedUploadCmd(t, v.src, v.prefix, "--incremental", "--prev-manifest", prev, "--direct-upload=false")
	out, err := e.balance(t, v.prefix, v.parent, nil, "--execute", "--yes", "--threshold", "1")
	require.NoError(t, err, out)
	require.NotEmpty(t, balanceChunks(t, e, v.prefix, v.parent), "the balance stored new chunks:\n%s", out)

	out, err = runResumeCmd(t, id)
	require.Error(t, err, "a resume must not record a version on a parent a balance rewrote: %s", out)
	var changed *parentChangedError
	require.True(t, errors.As(err, &changed), "%v", err)
	assert.ErrorContains(t, err, " was rewritten by a `cargoship balance --execute`, which ")
	assert.ErrorContains(t, err, v.parent)
	assert.NotContains(t, err.Error(), "a delete removes them")
	assert.NotContains(t, err.Error(), "as a dataset prune compacts")
	assertResumeWording(t, err, id)
	assert.NotContains(t, versionsUnder(t, e, v.prefix), id, "no version is recorded")
	_, serr := resume.LoadState(id)
	assert.NoError(t, serr, "a refusal before anything is written keeps the local state")
}
