package pipeline

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestNewPipeline_RefusesARunUnderAnExistingIDWithoutTheLock pins #3155
// review, round 7: only a fresh run, under an ID no run had, may go on
// without the lock of its upload's runs when it can't take it. A run under
// an upload's existing ID is refused: a resume, and one that found no saved
// progress and starts the upload over under its ID (startFresh), which
// takes the lock as a resume first. A config such a start-over left, with
// ResumeMode cleared and UploadID the upload's, was taken for a fresh run's,
// and went on without the lock.
func TestNewPipeline_RefusesARunUnderAnExistingIDWithoutTheLock(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("home", "") // plan9
	const id = "20261231-00000000000000a7"
	for _, c := range []struct {
		name string
		cfg  PipelineConfig
	}{
		{"a resume, or one that finds no saved progress and starts over", PipelineConfig{ResumeMode: true, ResumeUploadID: id}},
		{"the config a start-over leaves", PipelineConfig{UploadID: id, ResumeUploadID: id}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := c.cfg
			cfg.S3Client, cfg.S3Bucket, cfg.UseRealS3, cfg.EnableManifest = &s3.Client{}, "b", true, true
			var p *Pipeline
			var err error
			warned := captureStderr(t, func() { p, err = NewPipeline(&cfg) })
			if err == nil {
				_ = p.Close()
			}
			require.ErrorIs(t, err, resume.ErrLockUnwritable, "a run under an upload's ID is refused without its lock")
			assert.NotContains(t, warned, "runs without the lock")
		})
	}

	fresh := PipelineConfig{S3Client: &s3.Client{}, S3Bucket: "b", UseRealS3: true, EnableManifest: true}
	p, err := NewPipeline(&fresh)
	require.NoError(t, err, "a fresh run, under an ID it drew, goes on without the lock")
	assert.NoError(t, p.Close())
}
