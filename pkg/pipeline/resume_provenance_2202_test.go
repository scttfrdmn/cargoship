package pipeline

import (
	"encoding/json"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestKeepRecordedProvenance pins #2202 for `upload --resume`: the
// --git-metadata and --dvc-stage provenance the upload's state records is
// restored when this run extracted none, as a copy, and a run that extracted
// its own keeps it. A state saved before v0.53.0 records neither, and loads
// and resumes with neither, as before.
func TestKeepRecordedProvenance(t *testing.T) {
	git := &manifest.GitMetadata{Commit: "0123456789abcdef0123456789abcdef01234567", Branch: "main"}
	dvc := &manifest.DVCPipeline{StageName: "train", Command: "python train.py",
		Deps: []manifest.DVCDep{{Path: "data"}}, Params: map[string]any{"lr": 0.5}}
	state := &resume.UploadState{UploadID: "u",
		Settings: UploadSettingsFromConfig(&PipelineConfig{GitMetadataData: git, DVCPipelineData: dvc})}

	t.Run("restored when this run extracted none", func(t *testing.T) {
		cfg := &PipelineConfig{}
		KeepRecordedProvenance(cfg, state)
		assert.Equal(t, git, cfg.GitMetadataData)
		assert.Equal(t, dvc, cfg.DVCPipelineData)
		cfg.DVCPipelineData.Deps[0].Path, cfg.DVCPipelineData.Params["lr"] = "other", 0.1
		cfg.GitMetadataData.Branch = "other"
		assert.Equal(t, "data", state.Settings.DVCPipeline.Deps[0].Path, "a copy")
		assert.Equal(t, 0.5, state.Settings.DVCPipeline.Params["lr"])
		assert.Equal(t, "main", state.Settings.GitMetadata.Branch)
	})

	t.Run("this run's own is kept", func(t *testing.T) {
		own := &manifest.GitMetadata{Commit: "fedcba9876543210fedcba9876543210fedcba98"}
		cfg := &PipelineConfig{GitMetadataData: own}
		KeepRecordedProvenance(cfg, state)
		assert.Same(t, own, cfg.GitMetadataData, "given --git-metadata again, the run's extraction stands")
		assert.Equal(t, dvc, cfg.DVCPipelineData, "and the stage it didn't extract is restored")
	})

	var old resume.UploadState
	require.NoError(t, json.Unmarshal([]byte(`{"upload_id":"u","settings":{"file_checksums":true,"frame_size":16777216}}`), &old))
	for name, st := range map[string]*resume.UploadState{"no state": nil, "no settings": {UploadID: "u"},
		"a state saved before v0.53.0": &old} {
		t.Run(name, func(t *testing.T) {
			cfg := &PipelineConfig{}
			KeepRecordedProvenance(cfg, st)
			assert.Nil(t, cfg.GitMetadataData)
			assert.Nil(t, cfg.DVCPipelineData)
			if st != nil && st.Settings != nil {
				ApplyUploadSettings(cfg, st.Settings, io.Discard)
				assert.Nil(t, cfg.GitMetadataData, "cargoship resume and create upload --resume restore none either")
				assert.Nil(t, cfg.DVCPipelineData)
			}
		})
	}
}
