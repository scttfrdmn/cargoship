package pipeline

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// TestNewPipeline_RefusesFileSplitting pins #1628's file-splitting item.
// ChunkingConfig.EnableFileSplitting is out of the CLI's reach, and a
// library caller that set it got an upload whose every split file's chunk
// failed: the chunker records a part's Size as its length, and the archiver
// stores each file whole, so its check (#910) found the file "changed size
// since the scan". A pipeline config that sets it is refused, saying file
// splitting isn't supported; one that doesn't is built as before.
func TestNewPipeline_RefusesFileSplitting(t *testing.T) {
	for _, tc := range []struct {
		name     string
		chunking *chunking.ChunkingConfig
		refused  bool
	}{
		{"no chunking config", nil, false},
		{"file splitting off", &chunking.ChunkingConfig{MaxFileChunkSize: 200 << 20}, false},
		{"file splitting on", &chunking.ChunkingConfig{EnableFileSplitting: true, MaxFileChunkSize: 200 << 20}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewPipeline(&PipelineConfig{S3Bucket: "cargoship-test-1628", ChunkingConfig: tc.chunking})
			if !tc.refused {
				require.NoError(t, err)
				assert.NotNil(t, p)
				return
			}
			require.Error(t, err, "a split file's chunks would each fail the archiver's size check")
			t.Log(err)
			assert.Nil(t, p)
			assert.ErrorContains(t, err, "file splitting isn't supported")
			assert.ErrorContains(t, err, "EnableFileSplitting")
		})
	}
}
