package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeParentRefusal pins #1625's refusal: a resume whose parent is gone
// names the delete of what the interrupted upload stored, which nothing else
// removes, and of its local resume state. #1795 review round 2: the state
// and its parent snapshot are kept, since the resume has written nothing;
// they were removed. Any other failure is returned as it is.
func TestResumeParentRefusal(t *testing.T) {
	state := &resume.UploadState{UploadID: "20261205-child", Bucket: "b", Prefix: "p", SourceDir: t.TempDir()}
	require.NoError(t, resume.SaveState(state))
	require.NoError(t, resume.SaveParentSnapshot(state.UploadID, &resume.ParentSnapshot{UploadID: "20261205-parent"}))
	t.Cleanup(func() { _ = resume.DeleteState(state.UploadID) })

	other := errors.New("list s3://b/p/uploads/20261205-parent/: throttled")
	assert.Equal(t, other, resumeParentRefusal(state, other))
	assert.True(t, resume.StateExists(state.UploadID), "a parent that couldn't be listed may be there: the state stays")

	gone := incrementalParentError(parentRole{resumed: state.UploadID}, &parentChangedError{uploadID: "20261205-parent", what: "was deleted"})
	err := resumeParentRefusal(state, gone)
	var changed *parentChangedError
	assert.True(t, errors.As(err, &changed))
	assert.ErrorContains(t, err, "20261205-parent")
	assert.ErrorContains(t, err, "its local resume state is kept")
	assert.ErrorContains(t, err, "`cargoship delete s3://b/p/uploads/20261205-child`")
	assert.ErrorContains(t, err, "`cargoship resume clean 20261205-child`")
	assert.True(t, resume.StateExists(state.UploadID), "nothing was written, so the state stays")
	snap, serr := resume.LoadParentSnapshot(state.UploadID)
	require.NoError(t, serr)
	assert.NotNil(t, snap, "and its parent snapshot with it")
}

// TestTakenVersion: the newest other upload of the dataset at the resumed
// upload's number or after it, found through the listed chain for a legacy
// manifest that records no dataset ID; none for another dataset, an older
// version, or the upload itself.
func TestTakenVersion(t *testing.T) {
	m := func(id, dataset, prev string, ordinal int) *manifest.Manifest {
		return &manifest.Manifest{UploadID: id, DatasetID: dataset, PreviousManifestID: prev, VersionOrdinal: ordinal}
	}
	tests := []struct {
		name string
		all  []*manifest.Manifest
		want string
	}{
		{"none other", []*manifest.Manifest{m("v1", "d", "", 1), m("v2", "d", "v1", 2), m("self", "d", "v2", 3)}, ""},
		{"same number", []*manifest.Manifest{m("v1", "d", "", 1), m("v2", "d", "v1", 2), m("q", "d", "v2", 3)}, "q"},
		{"a later number", []*manifest.Manifest{m("v2", "d", "", 2), m("q", "d", "v2", 3), m("r", "d", "q", 4)}, "r"},
		{"another dataset", []*manifest.Manifest{m("x", "other", "", 3)}, ""},
		{"an older version", []*manifest.Manifest{m("v2", "d", "", 2)}, ""},
		{"a legacy manifest in the chain", []*manifest.Manifest{m("d", "", "", 1), m("v2", "", "d", 2), m("q", "", "v2", 3)}, "q"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := takenVersion(context.Background(), io.Discard, tt.all, "d", 3, "self", nil)
			if tt.want == "" {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tt.want, got.UploadID)
		})
	}

	// #1625 review: a manifest whose dataset can't be determined is its own
	// dataset's, as manifest.NextVersion takes it, and that is said.
	var warn bytes.Buffer
	orphaned := []*manifest.Manifest{m("q", "", "gone", 3), m("d", "", "gone", 4)}
	warned := map[string]bool{}
	got := takenVersion(context.Background(), &warn, orphaned, "d", 3, "self", warned)
	require.NotNil(t, got, "a legacy root is its own dataset, and its upload ID is the dataset's")
	assert.Equal(t, "d", got.UploadID)
	assert.Contains(t, warn.String(), "upload q, version 3 of a dataset, is taken as its own dataset's")
	// #1625 review round 3: the check at the manifest's write says it of one
	// the check before didn't.
	warn.Reset()
	takenVersion(context.Background(), &warn, orphaned, "d", 3, "self", warned)
	assert.Empty(t, warn.String(), "said once")
}

// TestCleanCompletedStates_RemovesOrphanedSnapshots pins #1625's review:
// `resume clean --completed` left a parent snapshot whose state was gone. It
// now removes one older than a day; a newer one may be a running upload's,
// which saves its state only once its first chunk is stored.
func TestCleanCompletedStates_RemovesOrphanedSnapshots(t *testing.T) {
	const orphan, recent = "20261205-clean-orphan", "20261205-clean-recent"
	snap := &resume.ParentSnapshot{UploadID: "20261205-parent", Objects: map[string]string{"k": "e"}}
	for _, id := range []string{orphan, recent} {
		require.NoError(t, resume.SaveParentSnapshot(id, snap))
		t.Cleanup(func() { _ = resume.DeleteState(id) })
	}
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	old := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(dir, orphan+resume.ParentSnapshotExtension), old, old))

	_, err = cleanCompletedStates(io.Discard, cleanLock)
	require.NoError(t, err)
	got, err := resume.LoadParentSnapshot(orphan)
	require.NoError(t, err)
	assert.Nil(t, got, "the orphaned snapshot is removed")
	got, err = resume.LoadParentSnapshot(recent)
	require.NoError(t, err)
	assert.NotNil(t, got, "a recent one may be a running upload's")
}

// TestCycleOf pins #1625's review: a cycle's state is told from an upload's,
// by the command the cycle records (round 3: a ghostship agent's from
// `cargoship sync`'s), or, saved before that, by the deletions only a cycle
// records, which can't tell the two commands apart. A resume of one is told
// to run that command's next cycle, not to upload with --incremental.
func TestCycleOf(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings *resume.UploadSettings
		want     string
	}{
		{"no settings", nil, ""},
		{"an upload --incremental", &resume.UploadSettings{PreviousUploadID: "p", AllowMixedRoots: new(bool)}, ""},
		{"an upload that builds on no version", &resume.UploadSettings{}, ""},
		// #1848 item 1: an upload's or a cycle's, which a state of then doesn't say.
		{"a state saved before v0.52.0 with no deletions", &resume.UploadSettings{PreviousUploadID: "p"}, cycleUnrecorded},
		{"a sync cycle", &resume.UploadSettings{PreviousUploadID: "p", Cycle: resume.CycleSync}, resume.CycleSync},
		{"a ghostship cycle", &resume.UploadSettings{PreviousUploadID: "p", Cycle: resume.CycleGhostship}, resume.CycleGhostship},
		{"a cycle saved before the cycle was recorded", &resume.UploadSettings{DeletedPaths: []string{"d"}}, cycleUnknown},
		// #1910 review round 2: a full version of a dataset, which only a
		// cycle saved before v0.52.0 (`sync --force`, or a ghostship full
		// re-upload): an upload numbers a version only on a parent.
		{"a full version of a dataset saved before v0.52.0",
			&resume.UploadSettings{DatasetID: "d", VersionOrdinal: 3}, cycleUnknown},
		{"the first version of a dataset", &resume.UploadSettings{DatasetID: "d", VersionOrdinal: 1}, ""},
		{"a full version with no dataset", &resume.UploadSettings{VersionOrdinal: 3}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, cycleOf(&resume.UploadState{Settings: tc.settings}))
		})
	}
	taken := &manifest.Manifest{UploadID: "u3", VersionOrdinal: 3}
	for _, tc := range []struct{ cycle, want, not string }{
		{resume.CycleSync, "Run the same `cargoship sync` again", "ghostship"},
		{resume.CycleGhostship, "Let the `cargoship ghostship run` agent run its next cycle", "Run the same `cargoship sync`"},
		{cycleUnknown, "Run the same `cargoship sync` again, or, for a `cargoship ghostship run` agent's cycle", ""},
		{"", "`cargoship upload --incremental`", "cycle"},
	} {
		msg := (&versionTakenError{uploadID: "u", ordinal: 3, taken: taken, cycle: tc.cycle}).Error()
		assert.Contains(t, msg, tc.want, tc.cycle)
		if tc.not != "" {
			assert.NotContains(t, msg, tc.not, tc.cycle)
		}
	}
	assert.Equal(t, resume.CycleSync, newSyncPipelineConfig(syncPipelineParams{}).SyncCycle,
		"a sync's pipeline records the cycle in its state")
	assert.Equal(t, resume.CycleGhostship,
		newSyncPipelineConfig(ghostshipPipelineParams(syncRunParams{}, nil, "", "", nil, "", 0)).SyncCycle,
		"and a ghostship agent's, its own")
}

// TestVersionUncheckedError pins #1625's review round 3: a number check that
// couldn't run at the manifest's write says what failed and what to run
// again, keeps the state, and is found among a run's failures.
func TestVersionUncheckedError(t *testing.T) {
	cause := errors.New("cargoship-test 503 SlowDown")
	err := &versionUncheckedError{uploadID: "u", datasetID: "d", ordinal: 3, why: "the destination's versions can't be listed",
		err: cause, role: parentRole{resumed: "u", again: "run `cargoship resume u` again"}}
	assert.Contains(t, err.Error(), "the version number upload u resumes as (version 3 of dataset d) couldn't be checked "+
		"just before its manifest was written: the destination's versions can't be listed (cargoship-test 503 SlowDown)")
	assert.Contains(t, err.Error(), "local resume state is kept: run `cargoship resume u` again")
	assert.ErrorIs(t, err, cause)
	assert.NotErrorIs(t, err, ErrUsage, "it isn't a usage error")
	wrapped := fmt.Errorf("failed to upload manifest to S3: %w", err)
	assert.Same(t, err, numberUnchecked([]error{errors.New("other"), wrapped}))
	assert.Nil(t, numberUnchecked([]error{errors.New("other")}))
}
