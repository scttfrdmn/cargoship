package pipeline

import (
	"context"
	"errors"
	"fmt"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// lockUpload takes the lock of upload id's runs on this machine for the
// run's lifetime (#3137): Run releases it as it returns, and Close when the
// pipeline isn't run. Two runs of one upload store at the same keys, and one's
// failure cleanup could delete what the other's manifest names, so a second
// run of the upload here is refused (resume.UploadLockedError). The lock is
// per machine; runs on two hosts are fenced from v0.59.0 (#3112).
//
// When the local resume state directory can't be written, a run that
// resumes nothing goes on without the lock, and says so: it can save no
// state there either, so no resume on this machine can find its upload. A
// resume is refused.
func (p *Pipeline) lockUpload(id string, resuming bool) error {
	l, err := resume.LockUpload(id)
	switch {
	case err == nil:
		p.uploadLocks = append(p.uploadLocks, l)
		return nil
	case !resuming && errors.Is(err, resume.ErrLockUnwritable):
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Upload %s runs without the lock that keeps a second run of it on "+
			"this machine out (#3137): %v\n", id, err)
		return nil
	}
	return err
}

// releaseUploadLocks releases the locks lockUpload took. A lock file it
// can't remove is left, and takes no lock with it: the next run of its
// upload takes it.
func (p *Pipeline) releaseUploadLocks() {
	for _, l := range p.uploadLocks {
		_ = l.Release()
	}
	p.uploadLocks = nil
}

// Close releases what a pipeline holds before it runs: the lock of its
// upload's runs on this machine (#3137). Run releases it as it returns, so
// only a caller that makes a pipeline and doesn't run it calls Close. It is
// safe to call more than once, after Run, and on a nil pipeline.
func (p *Pipeline) Close() error {
	if p == nil {
		return nil
	}
	p.releaseUploadLocks()
	return nil
}

// endRun ends what the run holds as it returns: the background goroutines
// of its transporter (#1991), and the lock of its upload's runs (#3137).
func (p *Pipeline) endRun() {
	p.closeTransporter()
	p.releaseUploadLocks()
}

// refuseCleanupOverManifest returns why a failure cleanup of the run's
// upload must delete nothing (#3137): a final manifest of the upload is
// stored, written by another run of it, from any host, whose objects are at
// this run's keys, or whether one is can't be told, as a HEAD that is denied
// or fails can't (manifest.StoredFinalManifest, the rule every delete under
// the upload's own uploads/<id>/ keeps). It returns nil when neither key
// holds a manifest.
//
// #3155 review: what a cleanup that can't tell says to run works as it is
// printed. A resume HEADs the same keys before it writes anything, and is
// refused when it can't tell either whether the upload completed, so the
// cleanup names what lets it tell (manifest.HeadUntoldRemedy), s3:ListBucket
// for a 403. It names no delete: one refuses an upload whose partial
// manifest was saved in the last five minutes, as keepForResume has just
// saved it, and lists the upload, which a role without s3:ListBucket can't.
func (p *Pipeline) refuseCleanupOverManifest(ctx context.Context, client headObjectAPI) error {
	id, bucket := p.config.UploadID, p.config.S3Bucket
	key, err := manifest.StoredFinalManifest(ctx, client, bucket, p.config.S3Prefix, id)
	switch {
	case key == "":
		return nil
	case err == nil:
		return fmt.Errorf("cleanup skipped: a final manifest of upload %s is stored, s3://%s/%s, which another run "+
			"of the upload wrote while this one ran; its objects are at this run's keys, so nothing was deleted "+
			"(#3137)", id, bucket, key)
	}
	p.keepForResume(ctx)
	return fmt.Errorf("cleanup skipped: whether a final manifest of upload %s is stored can't be told (HEAD "+
		"s3://%s/%s: %w). A final manifest another run of the upload wrote would name objects at this run's keys, so "+
		"nothing was deleted (#3137), and its partial manifest and local resume state are kept. A resume HEADs the "+
		"same keys before it writes anything: %s; then `cargoship resume %s` continues the upload", id, bucket, key,
		err, manifest.HeadUntoldRemedy(bucket, err), shellarg.Quote(id))
}

// keepForResume saves what a resume of the upload reads, its partial
// manifest and its local resume state, for a cleanup that deleted nothing as
// it can't tell whether a final manifest is stored (#3137). The run's objects
// stay, and `cargoship resume` continues the upload from them. A fresh run
// with a cleanup saves neither as it fails (keepResumeState), and may not
// have saved them yet, as it saves them on an interval.
func (p *Pipeline) keepForResume(ctx context.Context) {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.interruptSaveBound())
	defer cancel()
	if p.config.EnablePartialManifest && p.manifestBuilder != nil {
		if err := p.savePartialManifest(saveCtx); err != nil {
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Warning: failed to save the partial manifest for resume: %v\n", err)
		}
	}
	if p.config.EnableLocalState && p.uploadState != nil {
		if err := p.saveLocalState(); err != nil {
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Warning: failed to save the local resume state: %v\n", err)
		}
	}
}

// printKept says what a resumed run's cleanup keeps: the chunks and files
// it stored that the partial manifest records for the next --resume (#1009,
// #1338).
func printKept(chunks, files int) {
	if chunks > 0 {
		termsafe.Printf("\nKeeping the %d chunks this resumed run stored: the partial manifest records them for the next --resume\n", chunks)
	}
	if files > 0 {
		termsafe.Printf("\nKeeping the %d files this resumed run stored: the partial manifest records them for the next --resume\n", files)
	}
}
