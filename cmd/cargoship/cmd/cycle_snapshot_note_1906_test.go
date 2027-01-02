package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumableState pins #1906: a cycle names a snapshot it couldn't save
// with its failure only when it left a state a resume takes up. It counted
// any state file, and a completed cycle whose state couldn't be deleted is
// marked completed instead (#1438), which nothing resumes. Its note then
// named "a resume of this cycle" that no command would run. One that can't
// be read can't be resumed either.
func TestResumableState(t *testing.T) {
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	for _, tc := range []struct {
		name, id string
		write    func(t *testing.T, id string)
		want     bool
	}{
		{"none", "20261207-1906000000000001", func(*testing.T, string) {}, false},
		{"interrupted", "20261207-1906000000000002", func(t *testing.T, id string) {
			require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, Settings: &resume.UploadSettings{}}))
		}, true},
		{"marked completed", "20261207-1906000000000003", func(t *testing.T, id string) {
			require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, Completed: true,
				Settings: &resume.UploadSettings{}}))
		}, false},
		{"unreadable", "20261207-1906000000000004", func(t *testing.T, id string) {
			require.NoError(t, os.MkdirAll(dir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, id+resume.StateFileExtension), []byte("{"), 0o600))
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := tc.id
			t.Cleanup(func() { _ = os.Remove(filepath.Join(dir, id+resume.StateFileExtension)) })
			tc.write(t, id)
			assert.Equal(t, tc.want, resumableState(id))
		})
	}
}
