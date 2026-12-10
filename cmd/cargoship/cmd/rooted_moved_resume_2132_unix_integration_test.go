//go:build integration && unix

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_AMovedParentWithLostDataIsRefused is
// TestUpload_IncrementalOnAMovedParentWithLostDataIsRefused for `cargoship
// resume` of an interrupted `upload --incremental` whose state holds no
// snapshot of the version it builds on (#1761 review round 2). The resume
// checks that version's stored manifest, read afresh, against its objects.
// For a version moved to the current layout that has lost data, the resume
// recorded a version on it that didn't restore (#2139 review of 374d890b,
// H1). 308b5daf refuses it.
func TestResume_AMovedParentWithLostDataIsRefused(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	u, _ := interruptedIncrementalCmd(t, e, "resume-2132-moved")
	require.NoError(t, resume.DeleteParentSnapshot(u.id), "a state whose snapshot save failed")
	e.unrootUpload(t, u.prefix, u.parent)
	t.Logf("dropped %v", dropUploadData(t, e, u.prefix, u.parent))

	out, err := runResumeCmd(t, u.id)
	require.Error(t, err, "a resume must not build on a version whose data is gone:\n%s", out)
	t.Log(err)
	assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
	assert.ErrorContains(t, err, "upload "+u.parent+", the version upload "+u.id+" builds on, is missing")
	assert.Equal(t, ExitError, ExitCode(err))
}
