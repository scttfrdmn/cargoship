//go:build integration && unix

package cmd

import (
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_NoSnapshotParentWithLostDataIsRefused pins #1761's review round
// 2, item 2: a resume of an interrupted `upload --incremental` whose state
// holds no snapshot of the version it builds on (one saved before v0.52.0,
// one whose save failed, or a `cargoship sync` cycle's) didn't check that
// version for data a `cargoship delete` interrupted before its manifest
// removed. `upload --incremental` checks it when it starts (#1746), but a
// resume checks the version against that snapshot, and with none took a new
// one and went on. Both resumes recorded a version on it and exited 0, and
// its restore failed for every file it inherited. The resume now checks the
// version's stored manifest against its objects when it takes the snapshot,
// and refuses one missing its data.
func TestResume_NoSnapshotParentWithLostDataIsRefused(t *testing.T) {
	for i, c := range resumeCmds1759 {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			u, prev := interruptedIncrementalCmd(t, e, fmt.Sprintf("resume-1761-lost-%d", i))
			require.NoError(t, resume.DeleteParentSnapshotNoting(u.id, io.Discard), "a state whose snapshot save failed")
			t.Logf("dropped %v", dropUploadData(t, e, u.prefix, u.parent))

			out, err := c.run(t, e, u, prev)
			require.Error(t, err, "a resume must not build on a version whose data is gone:\n%s", out)
			t.Log(err)
			assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
			assert.ErrorContains(t, err, "upload "+u.parent+", the version upload "+u.id+" builds on, is missing")
			assert.ErrorContains(t, err, "cargoship delete s3://"+e.bucket+"/"+u.prefix+"/uploads/"+u.parent+"`",
				"it says how to finish the delete")
			assert.ErrorContains(t, err, "cargoship upload --incremental", "it says how to upload the source again")
			assert.ErrorContains(t, err, "cargoship delete s3://"+e.bucket+"/"+u.prefix+"/uploads/"+u.id+"`",
				"and how to delete what the upload stored")
			assert.NotContains(t, err.Error(), "--prev-manifest)", "it is said of the resume")
			assert.Equal(t, ExitError, ExitCode(err))
			assert.True(t, resume.StateExists(u.id), "#1795 review round 2: a refusal before anything is written keeps the local state")
			assert.ErrorContains(t, err, "cargoship resume clean "+u.id)
		})
	}
}
