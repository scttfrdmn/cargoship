package pipeline

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// checkUploadIDUnused refuses a fresh upload to S3 whose upload ID is already
// in use (manifest.RefuseUsedUploadID, #1436). A resume continues its own
// upload, so it is exempt, as is a resume that found no saved progress and
// starts over under the interrupted run's ID. That one stores its objects at
// the interrupted run's keys, over what that run stored there, with other
// bytes when the files changed since, so a final manifest of that run's that
// S3 stores late names bytes it doesn't record (landedManifestError).
func (p *Pipeline) checkUploadIDUnused(ctx context.Context) error {
	if !p.config.UseRealS3 || p.config.ResumeMode || p.config.ResumeUploadID != "" {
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
// #3154: a resume's key isn't another upload's. It is the upload's own,
// whose ID it continues, and its manifest was stored by an earlier run of
// the upload, whose write S3 got without answering and stored late
// (#3136), or by another resume of it. It said the ID was taken by another
// upload. What it says of the upload is what it checked against that
// manifest (landedManifestError).
func (p *Pipeline) manifestWriteError(ctx context.Context, what string, err error) error {
	if !errors.Is(err, manifest.ErrManifestExists) {
		return fmt.Errorf("%s: %w", what, err)
	}
	p.uploadIDTaken = true
	if p.resuming() {
		return p.landedManifestError(ctx, what, err)
	}
	return fmt.Errorf("%s: upload ID %s was taken by another upload while this one ran; its manifest is kept, "+
		"and this run's objects are left in place, since that upload's share their keys: %w", what, p.config.UploadID, err)
}

// resuming reports whether the run is a resume of an upload under its ID:
// one that continues it from its saved progress, or one that found none and
// starts it over, storing its objects at the interrupted run's keys
// (checkUploadIDUnused). Either may find the upload's own final manifest
// stored as it runs.
func (p *Pipeline) resuming() bool {
	return p.config.ResumeMode || p.config.ResumeUploadID != ""
}

// manifestNotWritten is the line a run whose final manifest wasn't written,
// with err, prints on stderr. #3154: a resume whose upload's own manifest
// was stored while it ran restores from that one (manifestWriteError).
func (p *Pipeline) manifestNotWritten(err error) string {
	if p.uploadIDTaken && p.resuming() {
		return fmt.Sprintf("Error: this resume's final manifest wasn't written, as the upload's own was stored while "+
			"it ran: %v", err)
	}
	return fmt.Sprintf("Error: the final manifest wasn't written, so the uploaded chunks can't be restored: %v", err)
}
