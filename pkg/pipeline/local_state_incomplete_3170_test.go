package pipeline

import (
	"fmt"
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

// TestNewPipeline_RefusesToResumeOverAnIncompleteState pins #3170 in the
// pipeline's first check (refuseConfig, which NewPipeline makes before it
// sets anything up): a resumed run whose upload's local state lacks a field every
// state records (resume.ErrIncomplete) is refused before it stores
// anything, naming the state's file and the field, with the way on,
// `cargoship resume clean <id>`, once. localUploadState took such a state
// for one it can't read, and the run saved a new state over it. Nothing is
// written over it.
func TestNewPipeline_RefusesToResumeOverAnIncompleteState(t *testing.T) {
	id := fmt.Sprintf("incomplete-3170-%x", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
	require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StartTime: time.Now(), SourceDir: "/data",
		Bucket: "b", Prefix: "p"}))
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	path := filepath.Join(dir, id+resume.StateFileExtension)
	before, err := os.ReadFile(path) // #nosec G304 -- the test's own state file
	require.NoError(t, err)

	cfg := DefaultUploadConfig()
	cfg.UseRealS3, cfg.ResumeMode, cfg.ResumeUploadID, cfg.UploadID = true, true, id, id
	cfg.S3Bucket, cfg.S3Prefix, cfg.SourcePath = "b", "p", t.TempDir()
	err = refuseConfig(cfg)
	require.ErrorIs(t, err, resume.ErrIncomplete)
	assert.Contains(t, err.Error(), "refusing to resume upload "+id+": kept the resume state of upload "+id+", "+path+
		", as it is, not written over: the resume state of upload "+id+" can't be used: its file, "+path+
		", records no settings")
	floortest.AssertEachWayOnOnce(t, err.Error(), "`cargoship resume clean "+id+"` removes it")
	after, err := os.ReadFile(path) // #nosec G304 -- the test's own state file
	require.NoError(t, err)
	assert.Equal(t, before, after, "nothing writes over it")
}
