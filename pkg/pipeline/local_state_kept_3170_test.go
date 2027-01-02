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

// TestNewPipeline_RefusesAVersionThatNamesNeitherItsCycleNorItsRoots pins
// #3170 review, round 3: a run whose config builds on a version and names
// neither the cycle it is nor whether it allows mixed roots saved a resume
// state resume.LoadState refuses, which every removal of it then kept, as
// the state of a completed upload. No command gives such a config; a run
// whose state no read takes (resume.Unreadable) is refused before it writes
// anything. One that names either is not, nor one that saves no state.
func TestNewPipeline_RefusesAVersionThatNamesNeitherItsCycleNorItsRoots(t *testing.T) {
	allow := false
	for _, tc := range []struct {
		name    string
		set     func(*PipelineConfig)
		refused string // what the refusal says the state records; "" for none
	}{
		{"neither", func(*PipelineConfig) {}, "records settings.previous_upload_id and neither settings.cycle nor " +
			"settings.allow_mixed_roots"},
		{"a cycle that doesn't say whether it tracks deletes", func(c *PipelineConfig) { c.SyncCycle = resume.CycleSync },
			"records settings.cycle and no settings.track_deletes"},
		{"a cycle", func(c *PipelineConfig) { c.SyncCycle, c.TrackDeletes = resume.CycleSync, &allow }, ""},
		{"--allow-mixed-roots=false", func(c *PipelineConfig) { c.AllowMixedRoots = &allow }, ""},
		{"no local state", func(c *PipelineConfig) { c.EnableLocalState = false }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultUploadConfig()
			cfg.UseRealS3, cfg.EnableLocalState = true, true
			cfg.S3Bucket, cfg.S3Prefix, cfg.SourcePath = "b", "p", t.TempDir()
			cfg.UploadID, cfg.PreviousUploadID = fmt.Sprintf("neither-3170-%x", time.Now().UnixNano()), "20261231-parent"
			tc.set(cfg)
			err := refuseConfig(cfg)
			if tc.refused == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, resume.ErrIncomplete)
			assert.Contains(t, err.Error(), "refusing the run: the resume state of upload "+cfg.UploadID+" would be "+
				"saved so that no read takes it: it "+tc.refused)
		})
	}
}

// TestNewPipeline_RefusesARunUnderAStateItCantRead pins #3170's review,
// round 4, rule D: a resume state is a record of keep.KindState, so a run
// never goes on to a save that will be refused. refusedLocalState checked
// only a run in ResumeMode, by its resume ID. A run saves its state under
// its upload ID whenever it stores to S3, and one given that ID, or a
// resume ID, outside ResumeMode, as a resume that found no progress and
// starts fresh under the ID, went on to store chunks whose progress no save
// of its state could record. Each is refused now, before it stores
// anything, naming the file, with the way on once.
func TestNewPipeline_RefusesARunUnderAStateItCantRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(cfg *PipelineConfig, id string)
		verb string
	}{
		{"its upload ID", func(cfg *PipelineConfig, id string) { cfg.UploadID = id }, "run"},
		{"a resume ID, outside ResumeMode", func(cfg *PipelineConfig, id string) { cfg.ResumeUploadID = id }, "run"},
		{"a resume ID, in ResumeMode", func(cfg *PipelineConfig, id string) {
			cfg.ResumeMode, cfg.ResumeUploadID, cfg.UploadID = true, id, id
		}, "resume"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := fmt.Sprintf("kept-3170-%x", time.Now().UnixNano())
			require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StartTime: time.Now(),
				SourceDir: "/data", Bucket: "b", Prefix: "p", Settings: &resume.UploadSettings{}}))
			dir, err := resume.GetStateDir()
			require.NoError(t, err)
			path := filepath.Join(dir, id+resume.StateFileExtension)
			t.Cleanup(func() { _ = os.Remove(path) })
			require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
			before := statFile3170(t, path)

			cfg := DefaultUploadConfig()
			cfg.UseRealS3 = true
			cfg.S3Bucket, cfg.S3Prefix, cfg.SourcePath = "b", "p", t.TempDir()
			tc.set(cfg, id)
			err = refuseConfig(cfg)
			require.Error(t, err, "a run under a state no read takes")
			assert.Contains(t, err.Error(), "refusing to "+tc.verb+" upload "+id+": kept the resume state of upload "+
				id+", "+path+", as it is, not written over")
			floortest.AssertEachWayOnOnce(t, err.Error(), "`cargoship resume clean "+id+"` removes it")
			assert.Equal(t, before, statFile3170(t, path), "nothing writes over it")
		})
	}
}
