package cmd

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_AnIncompleteStateIsRefused pins #3170 for `cargoship resume`:
// a local state that lacks a field every state this release saves records,
// as a release before v0.52.0 saved a cycle's (deletions and no cycle) or an
// upload's (a parent and no --allow-mixed-roots), is refused by `resume
// <id>` and `resume list`, exit 1, naming its file and the field, with the
// way on, `resume clean <id>`, once, and its file kept as it was. A resume
// took each absence for what that release meant by it. `resume clean <id>`
// removes it.
func TestResume_AnIncompleteStateIsRefused(t *testing.T) {
	no := false
	for _, tc := range []struct {
		name     string
		settings *resume.UploadSettings
		want     string
	}{
		{"a cycle's that records no cycle", &resume.UploadSettings{PreviousUploadID: "20261231-3170cccc00000000",
			DeletedPaths: []string{"gone.txt"}, AllowMixedRoots: &no}, "records settings.deleted_paths and no settings.cycle"},
		{"an upload's that records no --allow-mixed-roots", &resume.UploadSettings{
			PreviousUploadID: "20261231-3170cccc00000000"}, "records settings.previous_upload_id and neither " +
			"settings.cycle nor settings.allow_mixed_roots"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "20261231-3170cccc00000001"
			stateHome3166(t)
			// The refusal comes before any request; a resume that took the
			// state reached S3, so none can reach AWS here.
			empty := filepath.Join(t.TempDir(), "aws-config")
			require.NoError(t, os.WriteFile(empty, nil, 0o600))
			t.Setenv("AWS_CONFIG_FILE", empty)
			t.Setenv("AWS_SHARED_CREDENTIALS_FILE", empty)
			t.Setenv("AWS_PROFILE", "cargoship-test-no-such-profile")
			t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
			require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, Bucket: "b", Prefix: "p",
				SourceDir: t.TempDir(), StartTime: time.Now(), Settings: tc.settings}))
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
			dir, err := resume.GetStateDir()
			require.NoError(t, err)
			path := filepath.Join(dir, id+resume.StateFileExtension)
			before, err := os.ReadFile(path) // #nosec G304 -- the test's own file
			require.NoError(t, err)
			fact := "the resume state of upload " + id + " can't be used: its file, " + path + ", " + tc.want
			way := "`cargoship resume clean " + id + "` removes it"

			for _, args := range [][]string{{id}, {"list"}} {
				out, err := runResume3166(t, args...)
				require.Error(t, err, "resume %v:\n%s", args, out)
				assert.Equal(t, ExitError, ExitCode(err), "%v", err)
				assert.ErrorIs(t, err, resume.ErrIncomplete)
				assert.Contains(t, err.Error(), fact, args)
				floortest.AssertEachWayOnOnce(t, err.Error(), way)
				after, err := os.ReadFile(path) // #nosec G304 -- the test's own file
				require.NoError(t, err, "nothing removes it")
				assert.Equal(t, before, after, "nothing writes over it")
			}

			out, err := runResume3166(t, "clean", id)
			require.NoError(t, err, out)
			assert.False(t, resume.StateExists(id), "the way on removes it")
		})
	}
}
