package pipeline

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestNewPipeline_RefusesToResumeOverAStateItCantRead pins #3170 review,
// round 3: the pipeline's first check (refusedLocalState) refused only a
// state the format floor refuses, or one that lacks a field every state
// records. Over one that isn't a state's JSON, or that the file system won't
// read, the run went on, and localUploadState took it for none and saved a
// new state over it, a file no read had judged. It refuses each now, before
// it stores anything, naming the file, with the way on once, and nothing is
// written over it.
func TestNewPipeline_RefusesToResumeOverAStateItCantRead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, path string)
	}{
		{"not JSON", func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, []byte("{not a state"), 0o600))
		}},
		{"unreadable", func(t *testing.T, path string) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("a file mode doesn't stop this process reading the file")
			}
			require.NoError(t, os.Chmod(path, 0o000))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := fmt.Sprintf("kept-3170-%x", time.Now().UnixNano())
			require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StartTime: time.Now(),
				SourceDir: "/data", Bucket: "b", Prefix: "p", Settings: &resume.UploadSettings{}}))
			dir, err := resume.GetStateDir()
			require.NoError(t, err)
			path := filepath.Join(dir, id+resume.StateFileExtension)
			t.Cleanup(func() { _ = os.Chmod(path, 0o600); _ = os.Remove(path) })
			tc.damage(t, path)
			before := statFile3170(t, path)

			cfg := DefaultUploadConfig()
			cfg.UseRealS3, cfg.ResumeMode, cfg.ResumeUploadID, cfg.UploadID = true, true, id, id
			cfg.S3Bucket, cfg.S3Prefix, cfg.SourcePath = "b", "p", t.TempDir()
			err = refuseConfig(cfg)
			require.Error(t, err, "a resume over a state no read can judge")
			assert.Contains(t, err.Error(), "refusing to resume upload "+id+": kept the resume state of upload "+id+
				", "+path+", as it is, not written over")
			floortest.AssertEachWayOnOnce(t, err.Error(), "`cargoship resume clean "+id+"` removes it")
			assert.Equal(t, before, statFile3170(t, path), "nothing writes over it")
		})
	}
}

// statFile3170 is the mode and content of the file at path, read with its
// mode lifted for the read, then restored.
func statFile3170(t *testing.T, path string) string {
	t.Helper()
	fi, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(path, 0o600))
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own state file
	require.NoError(t, err)
	require.NoError(t, os.Chmod(path, fi.Mode().Perm()))
	return fi.Mode().String() + " " + string(data)
}
