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
// refuses when it is already in use (checkUploadIDUnused, #1436).
func freshUpload(config *PipelineConfig) bool {
	return !config.ResumeMode && config.ResumeUploadID == ""
}

// checkUploadIDUnused refuses a fresh upload to S3 whose upload ID is already
// in use (manifest.RefuseUsedUploadID, #1436). A resume continues its own
// upload, so it is exempt, as is a resume that found no saved progress and
// starts over under the interrupted run's ID. That one stores its objects at
// the interrupted run's keys, over what that run stored there, with other
// bytes when the files changed since, so a final manifest of that run's that
// S3 stores late may name bytes it doesn't hold. A resume says so of none it
// didn't write (ManifestStoredWhileResumingError).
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
//
// #3154: a resume's key isn't another upload's: it continues the upload's
// ID, which no fresh upload takes. It said the ID was taken by another
// upload. Review round 2: nor does it judge the manifest it found, which it
// didn't write (ManifestStoredWhileResumingError).
func (p *Pipeline) manifestWriteError(what string, err error) error {
	if !errors.Is(err, manifest.ErrManifestExists) {
		return fmt.Errorf("%s: %w", what, err)
	}
	p.uploadIDTaken = true
	if p.resuming() {
		return p.storedWhileResuming(what, err)
	}
	return fmt.Errorf("%s: upload ID %s was taken by another upload while this one ran; its manifest is kept, "+
		"and this run's objects are left in place, since that upload's share their keys: %w", what, p.config.UploadID, err)
}

// resuming reports whether the run is a resume of an upload under its ID:
// one that continues it from its saved progress, or one that found none and
// starts it over, storing its objects at the interrupted run's keys
// (checkUploadIDUnused). Either may find a final manifest stored at the
// upload's key as it runs, which it doesn't judge
// (ManifestStoredWhileResumingError).
func (p *Pipeline) resuming() bool {
	return p.config.ResumeMode || p.config.ResumeUploadID != ""
}

// manifestNotWritten is the line a run whose final manifest wasn't written,
// with err, prints on stderr. #3154: of a resume that found a final manifest
// stored at the upload's key, whether the upload restores from that one is
// for verify to say (ManifestStoredWhileResumingError).
func (p *Pipeline) manifestNotWritten(err error) string {
	if p.uploadIDTaken && p.resuming() {
		return fmt.Sprintf("Error: this resume's final manifest wasn't written, as a final manifest was stored at the "+
			"upload's key while it ran: %v", err)
	}
	return fmt.Sprintf("Error: the final manifest wasn't written, so the uploaded chunks can't be restored: %v", err)
}
