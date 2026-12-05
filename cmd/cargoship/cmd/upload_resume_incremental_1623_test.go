package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeIncremental covers resumeIncremental's cases without S3 (#1623):
// a resume must be the version the interrupted upload started as.
func TestResumeIncremental(t *testing.T) {
	dir := t.TempDir()
	prevFile := func(id string) string {
		p := filepath.Join(dir, id+".json")
		data, err := (&manifest.Manifest{UploadID: id}).ToJSON()
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(p, data, 0o600))
		return p
	}
	state := func(sync, parent string) *resume.UploadState {
		return &resume.UploadState{UploadID: "20261205-r", Settings: &resume.UploadSettings{SyncType: sync, PreviousUploadID: parent}}
	}
	full := state(manifest.SyncTypeFull, "")
	onP1 := state(manifest.SyncTypeIncremental, "p1")
	for _, tc := range []struct {
		name        string
		st          *resume.UploadState
		incremental bool
		prev        string
		refused     bool
	}{
		{"full, resumed full", full, false, "", false},
		{"full, resumed incremental", full, true, prevFile("p1"), true},
		{"incremental, resumed on its parent", onP1, true, prevFile("p1"), false},
		{"incremental, resumed on another", onP1, true, prevFile("p2"), true},
		{"incremental, resumed full", onP1, false, "", true},
		// A state saved before #1011 records no settings: nothing to check.
		{"no settings recorded", &resume.UploadState{UploadID: "20261205-old"}, true, prevFile("p2"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := resumeIncremental(tc.st, tc.incremental, tc.prev)
			if !tc.refused {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, tc.st.UploadID)
		})
	}

	err := resumeIncremental(onP1, true, filepath.Join(dir, "missing.json"))
	require.Error(t, err, "a --prev-manifest that can't be read can't be checked")
	assert.NotEqual(t, ExitUsage, ExitCode(err))
}
