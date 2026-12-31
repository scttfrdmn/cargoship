package pipeline

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// freshUpload reports whether config's run is a fresh upload: one that
// neither resumes an upload nor starts one over under its ID, as a resume
// that found no saved progress does (startFresh, which clears ResumeMode
// but keeps ResumeUploadID). Its ID is one NewPipeline drew, or one Run
// refuses when it is already in use (checkUploadIDUnused, #1436). It is the
// only run that goes on without the lock of its upload's runs when the lock
// can't be taken (lockUpload, #3155 review, round 7).
func freshUpload(config *PipelineConfig) bool {
	return !config.ResumeMode && config.ResumeUploadID == ""
}

// checkUploadIDUnused refuses a fresh upload to S3 whose upload ID is already
// in use (manifest.RefuseUsedUploadID, #1436). A resume continues its own
// upload, so it is exempt, as is a resume that found no saved progress and
// starts over under the interrupted run's ID, whose objects it replaces.
func (p *Pipeline) checkUploadIDUnused(ctx context.Context) error {
	if !p.config.UseRealS3 || !freshUpload(p.config) {
		return nil
	}
	client, ok := p.config.S3Client.(*s3.Client)
	if !ok || client == nil {
		return nil
	}
	return manifest.RefuseUsedUploadID(ctx, client, p.config.S3Bucket, p.config.S3Prefix, p.config.UploadID)
}

// manifestWriteError wraps the error of the final manifest write. When the
// key was taken (manifest.ErrManifestExists: another upload of this ID wrote its
// manifest while this one ran), the run leaves its objects in place, since that
// upload's share their keys (#1436).
func (p *Pipeline) manifestWriteError(what string, err error) error {
	if !errors.Is(err, manifest.ErrManifestExists) {
		return fmt.Errorf("%s: %w", what, err)
	}
	p.uploadIDTaken = true
	return fmt.Errorf("%s: upload ID %s was taken by another upload while this one ran; its manifest is kept, "+
		"and this run's objects are left in place, since that upload's share their keys: %w", what, p.config.UploadID, err)
}
