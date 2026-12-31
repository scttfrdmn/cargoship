package pipeline

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestNewPipeline_GoesOnWithNoHomeDirectory pins #3155's review, finding 3:
// with no home directory to find (HOME unset, as for a systemd system
// service, or USERPROFILE on Windows), the lock of the upload's runs (#3137)
// failed with an error lockUpload didn't take for ErrLockUnwritable, so
// NewPipeline refused a fresh run. Before the lock, such a run went ahead,
// and only its state saves warned. It goes ahead now, with the warning that
// it runs without the lock. A resume, which needs the state it can't find,
// is refused.
func TestNewPipeline_GoesOnWithNoHomeDirectory(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("home", "") // plan9
	fresh := PipelineConfig{S3Client: &s3.Client{}, S3Bucket: "b", UseRealS3: true, EnableManifest: true}
	p, err := NewPipeline(&fresh)
	require.NoError(t, err, "a run that resumes nothing goes on without the lock, as it went on without its state")
	assert.NoError(t, p.Close())

	resumed := PipelineConfig{S3Client: &s3.Client{}, S3Bucket: "b", UseRealS3: true, EnableManifest: true,
		ResumeMode: true, ResumeUploadID: "20261230-00000000000000dd"}
	_, err = NewPipeline(&resumed)
	assert.ErrorIs(t, err, resume.ErrLockUnwritable, "a resume can't find the state it continues")
}
