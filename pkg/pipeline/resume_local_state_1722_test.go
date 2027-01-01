package pipeline

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestSaveLocalState_NeverCountsLess pins #1722: a resumed run continues the
// state an earlier run saved, and its own counts start below the recorded
// ones. A save must not move the state back, or `resume list` and the
// prompt's <1% rule would read less progress than the upload has.
func TestSaveLocalState_NeverCountsLess(t *testing.T) {
	id := fmt.Sprintf("u-1722-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.DeleteState(id) })
	st := &resume.UploadState{UploadID: id, StartTime: time.Now(),
		TotalFiles: 240, TotalBytes: 240 << 20, CompletedFiles: 100, CompletedBytes: 100 << 20}
	p := &Pipeline{config: &PipelineConfig{}, uploadState: st,
		progress: &ProgressTracker{progress: Progress{TotalFiles: 10, TotalBytes: 10 << 20, StoredFiles: 25, StoredBytes: 25 << 20}}}

	require.NoError(t, p.saveLocalState())
	saved, err := resume.LoadState(id)
	require.NoError(t, err)
	assert.Equal(t, int64(240), saved.TotalFiles)
	assert.Equal(t, int64(240<<20), saved.TotalBytes)
	assert.Equal(t, int64(100), saved.CompletedFiles, "a resumed run's counts below the recorded ones don't replace them")
	assert.Equal(t, int64(100<<20), saved.CompletedBytes)

	p.progress.progress = Progress{TotalFiles: 240, TotalBytes: 240 << 20, StoredFiles: 175, StoredBytes: 175 << 20}
	require.NoError(t, p.saveLocalState())
	saved, err = resume.LoadState(id)
	require.NoError(t, err)
	assert.Equal(t, int64(175), saved.CompletedFiles, "once it has got further, the state records how far")
	assert.Equal(t, int64(175<<20), saved.CompletedBytes)
}

// TestLocalUploadState pins which local resume state a run saves (#1722): a
// resumed run continues the one the upload saved, and anything else starts a
// new one.
func TestLocalUploadState(t *testing.T) {
	src := t.TempDir()
	start := time.Now().Add(-time.Hour).Truncate(time.Second)
	saveState := func(t *testing.T, bucket string) string {
		t.Helper()
		id := fmt.Sprintf("u-1722-%d", time.Now().UnixNano())
		t.Cleanup(func() { _ = resume.DeleteState(id) })
		require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StartTime: start, SourceDir: src,
			Bucket: bucket, Prefix: "p", CompletedFiles: 7, Settings: &resume.UploadSettings{TagChunks: true}}))
		return id
	}
	config := func(id string, resumeRun bool) *PipelineConfig {
		return &PipelineConfig{UploadID: id, ResumeMode: resumeRun, ResumeUploadID: id,
			S3Bucket: "b", S3Prefix: "p", SourcePath: src}
	}

	t.Run("a resumed run continues the saved state", func(t *testing.T) {
		id := saveState(t, "b")
		st, _ := localUploadState(config(id, true))
		assert.True(t, st.StartTime.Equal(start), "the upload's start time")
		assert.Equal(t, int64(7), st.CompletedFiles)
		require.NotNil(t, st.Settings)
		assert.True(t, st.Settings.TagChunks, "the settings the upload started with")
	})
	t.Run("a fresh run starts a new state", func(t *testing.T) {
		id := saveState(t, "b")
		st, _ := localUploadState(config(id, false))
		assert.False(t, st.StartTime.Equal(start))
		assert.Zero(t, st.CompletedFiles)
	})
	t.Run("a resumed run with no saved state starts one", func(t *testing.T) {
		id := fmt.Sprintf("u-1722-none-%d", time.Now().UnixNano())
		st, _ := localUploadState(config(id, true))
		assert.Equal(t, id, st.UploadID)
		assert.Zero(t, st.CompletedFiles)
	})
	t.Run("a saved state of another destination isn't continued", func(t *testing.T) {
		id := saveState(t, "other-bucket")
		st, _ := localUploadState(config(id, true))
		assert.Equal(t, "b", st.Bucket)
		assert.Zero(t, st.CompletedFiles)
	})
	t.Run("a saved state that can't be read isn't continued", func(t *testing.T) {
		id := saveState(t, "b")
		dir, err := resume.GetStateDir()
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, id+resume.StateFileExtension), []byte("{"), 0o600))
		st, _ := localUploadState(config(id, true))
		assert.Equal(t, id, st.UploadID)
		assert.Zero(t, st.CompletedFiles)
	})

	// #1957 review round 3: a continued state that records no project takes
	// the run's, with its tags, which the resume gates and records under. One
	// that records a project keeps it, and one with no settings gets none.
	t.Run("the run's project, in a continued state that records none", func(t *testing.T) {
		id := saveState(t, "b")
		cfg := config(id, true)
		cfg.ProjectID, cfg.Tags = "q", map[string]string{"env": "x"}
		st, _ := localUploadState(cfg)
		require.NotNil(t, st.Settings)
		assert.Equal(t, "q", st.Settings.ProjectID)
		assert.Equal(t, map[string]string{"env": "x"}, st.Settings.Tags)
		assert.True(t, st.Settings.TagChunks, "and the settings it records")
	})
	t.Run("a continued state's own project", func(t *testing.T) {
		id := fmt.Sprintf("u-1722-%d", time.Now().UnixNano())
		t.Cleanup(func() { _ = resume.DeleteState(id) })
		require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StartTime: start, SourceDir: src,
			Bucket: "b", Prefix: "p", Settings: &resume.UploadSettings{ProjectID: "p1", Tags: map[string]string{"env": "y"}}}))
		cfg := config(id, true)
		cfg.ProjectID, cfg.Tags = "q", map[string]string{"env": "x"}
		st, _ := localUploadState(cfg)
		assert.Equal(t, "p1", st.Settings.ProjectID)
		assert.Equal(t, map[string]string{"env": "y"}, st.Settings.Tags)
	})
	t.Run("a continued state with no settings", func(t *testing.T) {
		id := fmt.Sprintf("u-1722-%d", time.Now().UnixNano())
		t.Cleanup(func() { _ = resume.DeleteState(id) })
		require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StartTime: start, SourceDir: src,
			Bucket: "b", Prefix: "p"}))
		cfg := config(id, true)
		cfg.ProjectID = "q"
		st, _ := localUploadState(cfg)
		assert.Nil(t, st.Settings, "a state saved before #1011 records none")
	})
}

// TestInterruptedMessage pins #1722: the interrupt message said "the resume
// state is saved" when only the partial manifest was, as on every resumed
// run, which saved no local state. #2314 (#1742 item 2): and it names no way
// to continue the run. It said "run the same command with --resume" for
// every run, though sync, migrate, `cargoship resume` and a ghostship cycle
// take no --resume; each command's error names its own way on.
func TestInterruptedMessage(t *testing.T) {
	for _, tc := range []struct {
		partial, local bool
		want           string
	}{
		{true, true, "kept and the resume state is saved\n"},
		{false, true, "kept and the resume state is saved\n"},
		{true, false, "its partial manifest is saved in S3, but its local resume state isn't\n"},
	} {
		msg := interruptedMessage("u", tc.partial, tc.local)
		assert.Contains(t, msg, "Upload u interrupted: the chunks stored so far are kept")
		assert.Contains(t, msg, tc.want, "partial %v, local %v", tc.partial, tc.local)
		assert.NotContains(t, msg, "--resume", "the command's error names the way on, not the pipeline")
	}
	assert.Empty(t, interruptedMessage("u", false, false), "nothing saved, nothing said")
}

// TestRecordTransferMode_LeavesAnOldStatesSettingsUnrecorded pins the merge of
// #1722 with #1628's review (TestUploadResume_AutoTierAfterAResumeOfAnOldState).
// A resumed run continues the state its upload saved, and one saved before
// #1011 recorded no settings. Recording the transfer mode made them
// Settings{TransferMode: "chunked"}: settings recorded as their zero values,
// so a resume read the upload as started without --auto-tier, and refused one
// with it, and took no exclude patterns, compression level or the like. They
// stay unrecorded; a resume of such a state takes the mode from what its
// partial manifest stored (#1338). A state that records settings records the
// mode.
func TestRecordTransferMode_LeavesAnOldStatesSettingsUnrecorded(t *testing.T) {
	old := &resume.UploadState{UploadID: "u"}
	(&Pipeline{uploadState: old}).recordTransferMode(false)
	assert.Nil(t, old.Settings, "no settings recorded, not zero ones")

	recorded := &resume.UploadState{UploadID: "u", Settings: &resume.UploadSettings{CompressionLevel: 3}}
	(&Pipeline{uploadState: recorded}).recordTransferMode(true)
	require.NotNil(t, recorded.Settings)
	assert.Equal(t, resume.TransferModeDirect, recorded.Settings.TransferMode)
	assert.Equal(t, 3, recorded.Settings.CompressionLevel)
}

// TestSaveLocalState_KeepsTheContinuedStatesAccessRecords pins #1729's
// review, F1: a resumed run continues the state its upload saved (#1722),
// whose access records (#1825) are every file an earlier run scanned. The
// run's own records fill as its scan goes, so a save before the scan finished
// (the periodic save, an interrupt, a failure) replaced the state's records
// with the files scanned so far. The next resume tiered the others by their
// current access times, which the earlier runs' reads refreshed, so it chunked
// them otherwise and stored them again, in other classes, orphaning the billed
// chunks. A save keeps the records the run hasn't made again, and takes the
// run's for the files it has.
func TestSaveLocalState_KeepsTheContinuedStatesAccessRecords(t *testing.T) {
	id := fmt.Sprintf("u-1729-f1-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.DeleteState(id) })
	st := &resume.UploadState{UploadID: id, StartTime: time.Now(), Settings: &resume.UploadSettings{
		Tier: &resume.TierSettings{HotDays: 30, AccessRecords: map[string]string{"a": "a-recorded", "b": "b-recorded"}}}}
	p := &Pipeline{config: &PipelineConfig{}, uploadState: st, progress: &ProgressTracker{},
		accessRecords: map[string]string{"a": "a-modified"}} // the scan has reached a, which changed since

	require.NoError(t, p.saveLocalState())
	saved, err := resume.LoadState(id)
	require.NoError(t, err)
	require.NotNil(t, saved.Settings)
	require.NotNil(t, saved.Settings.Tier)
	assert.Equal(t, map[string]string{"a": "a-modified", "b": "b-recorded"}, saved.Settings.Tier.AccessRecords,
		"b, which the scan hasn't reached, keeps its record, and a takes the run's")
}
