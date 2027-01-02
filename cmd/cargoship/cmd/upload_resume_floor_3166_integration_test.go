//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUploadResume_NamesAStateTheFloorRefusedByTheFloor pins #3166 review
// round 4: `upload --resume` whose look for the upload skipped a state the
// format floor refused, which may be the upload's, named it as one that
// can't be read, with "fix each, move it aside, or remove it with `cargoship
// resume clean <upload-id>`", one a later release saved included, which
// that release reads and `resume clean` keeps. It names each by the floor
// now, with the way on from it: to upgrade, for a later release's, which is
// kept; `cargoship resume clean <id>`, for one a release before v0.58.0
// saved. The fix, move or removal is of the states that can't be read
// alone. Each exits 1, and stores nothing.
func TestUploadResume_NamesAStateTheFloorRefusedByTheFloor(t *testing.T) {
	const (
		refusedID = "20261231-00000000003166aa"
		corruptID = "20261231-00000000003166bb"
	)
	for _, tc := range []struct {
		name    string
		mark    string
		corrupt bool // a state that can't be read beside it
	}{
		{name: "a later release", mark: laterMark},
		{name: "a release before v0.58.0", mark: ""},
		{name: "a later release, beside one that can't be read", mark: laterMark, corrupt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3166 a\n"})
			const prefix = "resume-floor-3166"
			require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: refusedID, SourceDir: src, Bucket: "b",
				Prefix: prefix, StartTime: time.Now(), TotalFiles: 1, Settings: &resume.UploadSettings{}}))
			file := stateFileOf(t, refusedID)
			before := string(asFloorFile(t, file, tc.mark))
			corrupt := filepath.Join(filepath.Dir(file), corruptID+resume.StateFileExtension)
			if tc.corrupt {
				require.NoError(t, os.WriteFile(corrupt, []byte(`{"upload_id": "`+corruptID+`", "source_dir":`), 0o600))
			}

			out, err := e.upload(t, src, prefix, "--resume")
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			msg := err.Error()
			assert.Contains(t, msg, "--resume: no readable resume state of an upload of "+src)
			assert.Contains(t, msg, "the resume state of upload "+refusedID+": ", "the refusal names the state")
			assert.Contains(t, msg, "Nothing was uploaded")
			switch {
			case tc.corrupt:
				assert.ErrorIs(t, err, floor.ErrNewer)
				assert.Contains(t, msg, "these resume states can't be read, or the format floor refused them")
				assert.Contains(t, msg, corrupt+"; the resume state of upload "+refusedID+": ")
				assert.Contains(t, msg, "Fix each that can't be read, move it aside, or remove it with `cargoship "+
					"resume clean <upload-id>`; go on from each the format floor refused as stated here")
				assert.Contains(t, msg, "upgrade cargoship to read it; its file, "+file+", is kept as it is")
			case tc.mark == "":
				assert.ErrorIs(t, err, floor.ErrBelow)
				assert.Contains(t, msg, "the format floor refused these resume states, so any of them may be it")
				assert.Contains(t, msg, floor.Message+"; its file is "+file+", which `cargoship resume clean "+refusedID+
					"` removes")
			default:
				assert.ErrorIs(t, err, floor.ErrNewer)
				assert.Contains(t, msg, "the format floor refused these resume states, so any of them may be it")
				assert.Contains(t, msg, "upgrade cargoship to read it; its file, "+file+", is kept as it is")
				for _, advice := range []string{"clean", "remove", "move", "can't be read"} {
					assert.NotContains(t, msg, advice, "nothing says to remove, or fix, a later release's state")
				}
				assert.NotContains(t, out, "resume clean", "nor any line before it")
			}
			assert.Equal(t, before, readFile3166(t, file), "the state is as it was")
			assert.Empty(t, e.keys(t, prefix), "a refused --resume stores nothing")
		})
	}
}
