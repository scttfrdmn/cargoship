package pipeline

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestNewPipeline_LocalStateRecordsSettings pins the wiring half of #1011: the
// local state a real-S3 pipeline saves must record the upload's settings, or
// `cargoship resume` has nothing to rebuild them from.
func TestNewPipeline_LocalStateRecordsSettings(t *testing.T) {
	p, err := NewPipeline(&PipelineConfig{
		UseRealS3: true, S3Client: &s3.Client{}, S3Bucket: "b", S3Prefix: "p", UploadID: "u-1",
		SourcePath: "/data", ShardCount: 4, FileChecksums: false, FrameSize: 1 << 20,
		ExcludePatterns: []string{"#recycle"}, WriterID: "nas-1", ProjectID: "proj",
	})
	require.NoError(t, err)
	defer p.cancel()
	st, ok := p.uploadState.(*resume.UploadState)
	require.True(t, ok, "a real-S3 pipeline keeps local state")
	require.NotNil(t, st.Settings, "the saved state must record the upload settings")
	assert.Equal(t, []string{"#recycle"}, st.Settings.ExcludePatterns)
	assert.False(t, st.Settings.FileChecksums)
	assert.Equal(t, int64(1<<20), st.Settings.FrameSize)
	assert.Equal(t, "nas-1", st.Settings.WriterID)
	assert.Equal(t, "proj", st.Settings.ProjectID)
	assert.Len(t, st.Shards, 4)
}
