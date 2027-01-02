package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeIncremental covers resumeIncremental's cases without S3 (#1623):
// a resume must be the version the interrupted upload started as.
func TestResumeIncremental(t *testing.T) {
	prev := func(id string) *manifest.Manifest { return &manifest.Manifest{UploadID: id} }
	state := func(sync, parent string) *resume.UploadState {
		return &resume.UploadState{UploadID: "20261205-r", Settings: &resume.UploadSettings{SyncType: sync, PreviousUploadID: parent}}
	}
	full := state(manifest.SyncTypeFull, "")
	onP1 := state(manifest.SyncTypeIncremental, "p1")
	// #1623 review: the type without a parent can't be checked, and a sync's
	// state, which records its deletions, is `cargoship resume`'s.
	noParent := state(manifest.SyncTypeIncremental, "")
	fromSync := state(manifest.SyncTypeIncremental, "p1")
	fromSync.Settings.DeletedPaths = []string{"/src/gone.txt"}
	for _, tc := range []struct {
		name        string
		st          *resume.UploadState
		incremental bool
		prev        *manifest.Manifest
		refused     string // "" = allowed
	}{
		{"full, resumed full", full, false, nil, ""},
		{"full, resumed incremental", full, true, prev("p1"), "started as a full upload"},
		{"incremental, resumed on its parent", onP1, true, prev("p1"), ""},
		{"incremental, resumed on another", onP1, true, prev("p2"), "--prev-manifest is upload p2"},
		{"incremental, resumed full", onP1, false, nil, "builds on upload p1"},
		{"incremental with no parent recorded, resumed full", noParent, false, nil, "doesn't record the version"},
		{"incremental with no parent recorded, resumed incremental", noParent, true, prev("p1"), "doesn't record the version"},
		{"a sync's, resumed on its parent", fromSync, true, prev("p1"), "cargoship resume 20261205-r"},
		// A state with no settings, as create upload records one it finds by its partial manifest alone: nothing to check.
		{"no settings recorded", &resume.UploadState{UploadID: "20261205-old"}, true, prev("p2"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := resumeIncremental(tc.st, tc.incremental, tc.prev)
			if tc.refused == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, tc.st.UploadID)
			assert.ErrorContains(t, err, tc.refused)
		})
	}
}
