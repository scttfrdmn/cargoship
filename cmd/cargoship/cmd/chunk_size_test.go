package cmd

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestNewResumePipelineConfig_ChunkSize pins #1492 for resume: a resume groups
// files the way the interrupted run did (#904). Before v0.51.0, create upload
// recorded --chunk-size-mb (200 by default) in the state, but nothing applied
// it, so that run was sized adaptively. Only a state that says the size was
// applied gets it back.
func TestNewResumePipelineConfig_ChunkSize(t *testing.T) {
	for _, tc := range []struct {
		name   string
		state  resume.UploadState
		wantMB int
	}{
		{"fixed size, as saved since v0.51.0", resume.UploadState{ChunkSizeMB: 64, ChunkSizeFixed: true}, 64},
		{"a pre-v0.51.0 create upload state, adaptive", resume.UploadState{ChunkSizeMB: 200}, 0},
		{"adaptive", resume.UploadState{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantMB, newResumePipelineConfig(&tc.state, nil, nil, io.Discard).ForceChunkSizeMB)
		})
	}
}

// TestNewUploadState_RecordsAFixedChunkSize: the state a fixed-size upload
// saves says the size was applied, and an adaptive one's doesn't (#1492).
func TestNewUploadState_RecordsAFixedChunkSize(t *testing.T) {
	st := pipeline.NewUploadState(&pipeline.PipelineConfig{UploadID: "u", ForceChunkSizeMB: 32})
	assert.Equal(t, 32, st.ChunkSizeMB)
	assert.True(t, st.ChunkSizeFixed)
	assert.False(t, pipeline.NewUploadState(&pipeline.PipelineConfig{UploadID: "u"}).ChunkSizeFixed)
}

// TestCreateUpload_ChunkSizeFlag: --chunk-size-mb defaults to 0 (adaptive,
// which every create upload was in practice), and a size the chunker can't
// use is a usage error before any AWS call (#1492).
func TestCreateUpload_ChunkSizeFlag(t *testing.T) {
	c := NewCreatePipelineCmd()
	def, err := c.Flags().GetInt64("chunk-size-mb")
	require.NoError(t, err)
	assert.Zero(t, def, "the default must be adaptive")

	unparseableConfigHome(t, "")
	src := t.TempDir()
	for _, mb := range []string{"-1", "1", "4", "5121"} {
		t.Run(mb, func(t *testing.T) {
			_, err := runRoot(t, "create", "upload", src, "--bucket", "b", "--quiet", "--chunk-size-mb", mb)
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "--chunk-size-mb")
		})
	}
}
