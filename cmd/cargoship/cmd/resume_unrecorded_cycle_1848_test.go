package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_AStateSavedBeforeV052IsNotTakenForAnUploads pins #1848 item 1.
// A state records the command whose cycle it is since #1759, which no
// release had before v0.52.0. Before this fix, a v0.51 cycle's state that
// recorded no deletions read as an upload's, so a refusal of its resume named only
// `cargoship upload --incremental … --prev-manifest`, which records none of
// the files the cycle found deleted, even for a ghostship writer. An
// `upload --incremental` records --allow-mixed-roots since v0.52.0 (#1827),
// so a state that builds on a version and records neither that nor a cycle
// was saved before then, by any of the three: its refusal names the way on
// for each. A v0.52 upload's names the upload's alone, as before.
func TestResume_AStateSavedBeforeV052IsNotTakenForAnUploads(t *testing.T) {
	no := false
	taken := &manifest.Manifest{UploadID: "u3", VersionOrdinal: 3}
	refusal := func(s *resume.UploadSettings) string {
		state := &resume.UploadState{UploadID: "u", Settings: s}
		return (&versionTakenError{uploadID: "u", ordinal: 3, taken: taken, cycle: cycleOf(state)}).Error()
	}
	const (
		upload    = "`cargoship upload --incremental` and the manifest of the dataset's current version as --prev-manifest"
		sync      = "run the same `cargoship sync` again"
		ghostship = "let the `cargoship ghostship run` agent run its next cycle"
	)

	msg := refusal(&resume.UploadSettings{PreviousUploadID: "p", DatasetID: "d", VersionOrdinal: 3})
	for _, way := range []string{upload, sync, ghostship} {
		assert.Contains(t, msg, way, "a state saved before v0.52.0 names each way on")
	}
	assert.Contains(t, msg, "a state saved before v0.52.0 doesn't record which command that was")

	msg = refusal(&resume.UploadSettings{PreviousUploadID: "p", DatasetID: "d", VersionOrdinal: 3, AllowMixedRoots: &no})
	assert.Contains(t, msg, "Upload the source again with "+upload, "a v0.52 upload's, as before")
	assert.NotContains(t, msg, "cycle")

	msg = refusal(&resume.UploadSettings{PreviousUploadID: "p", DeletedPaths: []string{"gone"}})
	assert.Contains(t, msg, "Run the same `cargoship sync` again, or, for a `cargoship ghostship run` agent's cycle",
		"one with deletions is a cycle's, as before")
	assert.NotContains(t, msg, "--prev-manifest")

	// #1910 review round 2: a full version of a dataset, of a v0.51
	// `sync --force` or a ghostship full re-upload, builds on no version and
	// records no cycle. No upload saves such a state: an upload numbers a
	// version only in incremental mode, on a parent. It read as an
	// upload's, and its refusal named `upload --incremental`, which brings
	// back on restore the files the full version left out.
	msg = refusal(&resume.UploadSettings{DatasetID: "d", VersionOrdinal: 3})
	assert.Contains(t, msg, "Run the same `cargoship sync` again, or, for a `cargoship ghostship run` agent's cycle",
		"a full version of a dataset is a cycle's")
	assert.NotContains(t, msg, "--prev-manifest")

	// #1863's --allow-mixed-roots warning doesn't take such a state for a
	// cycle's, which takes no --allow-mixed-roots.
	rule := resumedMixedRootsRule(&resume.UploadState{Settings: &resume.UploadSettings{PreviousUploadID: "p"}}, false)
	assert.Contains(t, rule.unrecorded, "saved before v0.52.0, doesn't record whether it was run with --allow-mixed-roots")
	assert.NotContains(t, rule.unrecorded, "this upload was run by")
}
