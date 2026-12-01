package pipeline

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestApplyUploadSettings_TransferMode: a resume keeps the recorded transfer
// mode whatever the workload would choose (#1282), and a state saved before the
// mode was recorded chooses as before.
func TestApplyUploadSettings_TransferMode(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mode           string
		files, bytes   int64
		wantDirectMode bool
	}{
		{"chunked stays chunked on a tiny tree", resume.TransferModeChunked, 3, 3 << 10, false},
		{"direct stays direct on a tree automatic mode would pack", resume.TransferModeDirect, 5000, 50 << 30, true},
		{"no recorded mode: automatic, tiny tree", "", 3, 3 << 10, true},
		{"no recorded mode: automatic, many files", "", 5000, 50 << 30, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := PipelineConfig{S3Client: &s3.Client{}, S3Bucket: "b"}
			ApplyUploadSettings(&cfg, &resume.UploadSettings{TransferMode: tc.mode})
			p, err := NewPipeline(&cfg)
			require.NoError(t, err)
			defer p.cancel()
			assert.Equal(t, tc.wantDirectMode, p.shouldUseDirectUpload(tc.files, tc.bytes))
		})
	}
}

// TestRecordTransferMode: the mode lands in the local state's settings.
func TestRecordTransferMode(t *testing.T) {
	for _, direct := range []bool{true, false} {
		p := &Pipeline{uploadState: &resume.UploadState{}}
		p.recordTransferMode(direct)
		want := resume.TransferModeChunked
		if direct {
			want = resume.TransferModeDirect
		}
		assert.Equal(t, want, p.uploadState.(*resume.UploadState).Settings.TransferMode)
	}
	(&Pipeline{}).recordTransferMode(true) // no state: no-op
}
