package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeParentRefusal pins #1625's refusal: a resume whose parent is gone
// removes the upload's local resume state and its parent snapshot, as the
// check at the manifest's write does, says so, and names the delete of what
// the interrupted upload stored, which nothing else removes. Any other
// failure is returned as it is, and the state kept.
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
	assert.ErrorContains(t, err, "local resume state was removed")
	assert.ErrorContains(t, err, "`cargoship delete s3://b/p/uploads/20261205-child`")
	assert.False(t, resume.StateExists(state.UploadID), "the upload can't be resumed, so its state goes")
	snap, serr := resume.LoadParentSnapshot(state.UploadID)
	require.NoError(t, serr)
	assert.Nil(t, snap, "and its parent snapshot with it")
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
			got := takenVersion(context.Background(), tt.all, "d", 3, "self")
			if tt.want == "" {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tt.want, got.UploadID)
		})
	}
}
