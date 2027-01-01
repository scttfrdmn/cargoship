package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// lockUpload takes the lock of upload id's runs under this state directory
// until Close (#3137). Two runs of one upload store at the same keys, and
// one's failure cleanup could delete what the other's manifest names, so a
// second run of the upload there is refused (resume.UploadLockedError). The
// lock is per state directory, so per home directory
// (resume.UnderStateDir, #3210); runs that share no lock file, under
// another home directory on this host or on another host, are fenced from
// v0.59.0 (#3112).
//
// #3155 review, round 3: Run doesn't release it. Every delete under the
// upload's uploads/<id>/ holds it, a command's once the run returns too, as
// a refused version's delete is (refusedIncremental), so the command closes
// the pipeline once its last cleanup or delete is done.
//
// Every run takes the lock, or is refused before it stores anything (#3155
// review, rounds 7 and 8). Until round 8 a fresh run that couldn't take it
// (resume.ErrLockUnwritable), as when the local resume state directory
// can't be written, went on without it, with a warning, and left no lock
// file: once the directory was fixed, as the warning said, while the run
// still went on, a delete took a lock nothing held, and deleted what the
// run was storing. The refusal names the fix, as the delete's does, and
// what to mount in a container (containerStateFix).
func (p *Pipeline) lockUpload(id string) error {
	l, err := resume.LockUpload(id)
	switch {
	case err == nil:
		p.uploadLocks = append(p.uploadLocks, l)
		return nil
	case errors.Is(err, resume.ErrLockUnwritable):
		return fmt.Errorf("refusing to run upload %s, so nothing was stored: the lock that keeps a second run of it "+
			"%s out (#3137) can't be taken: %w%s", id, resume.UnderThisStateDir(), err, containerStateFix())
	}
	return err
}

// containerStateFix is what to do about a refusal for the lock in a
// container, as a fleet agent's (#3155 review, rounds 9 and 10): mount a
// directory the agent's uid can write at the one that holds its state
// directory, both named as resolved, or run the agent as the image's user,
// as the compose file `ghostship init` writes does. Until round 8 such an
// agent went on with a warning every cycle and uploaded; it is refused
// every cycle now. It names no cause it can't see. Round 9's blamed the
// compose file's cargoship-state volume, which uid 65532 owns, for an agent
// run as another uid, as user: "1027:100"; but the image sets no HOME, and
// has no passwd entry for such a uid, so Docker gives it HOME=/, and its
// state directory is /.cargoship/state, on the read-only root filesystem,
// not on the volume. It is "" with no home directory to find the state
// directory in: the refusal says to set HOME.
func containerStateFix() string {
	dir, err := resume.GetStateDir()
	if err != nil {
		return ""
	}
	return fmt.Sprintf(". In a container, as a fleet agent's, mount a directory %s can write at %s, which holds the "+
		"state directory, %s, and the agent's manifest cache and config baseline, or run the agent as the image's "+
		"user, as the compose file `ghostship init` writes does", thisUser(), filepath.Dir(dir), dir)
}

// thisUser is the user this process runs as, by its uid where it has one:
// "this user" on Windows.
func thisUser() string {
	if uid := os.Getuid(); uid >= 0 {
		return fmt.Sprintf("uid %d", uid)
	}
	return "this user"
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

// Close releases what a pipeline holds past its run: the lock of its
// upload's runs under this state directory (#3137), which NewPipeline takes. A caller
// closes every pipeline NewPipeline returns, run or not, once it is done
// with the run's upload: after its own cleanup and deletes of it, which so
// run under the lock too (#3155 review, round 3). A caller that runs
// pipelines in a loop, as a fleet agent's cycles, closes each, so no lock
// is held past its cycle. It is safe to call more than once, and on a nil
// pipeline.
func (p *Pipeline) Close() error {
	if p == nil {
		return nil
	}
	p.releaseUploadLocks()
	return nil
}

// refuseCleanupOverManifest returns why a failure cleanup of the run's
// upload must delete nothing (#3137): a final manifest of the upload is
// stored, written by another run of it, from any host, whose objects are at
// this run's keys, or whether one is can't be told, as a HEAD that is denied
// or fails can't (manifest.StoredFinalManifest, the rule every delete under
// the upload's own uploads/<id>/ keeps). It returns nil when no key holds a
// manifest.
//
// #3155 review: what a cleanup that can't tell says to run works as it is
// printed. A resume HEADs the same keys before it writes anything, and is
// refused when it can't tell either whether the upload completed, so the
// cleanup names what lets it tell (manifest.HeadUntoldRemedy). Round 2: it
// names the resume only when the upload's local resume state is there once
// keepForResume saved it, and the run took the upload's lock, as a resume
// must; otherwise, what is left in S3, and the delete's dry run, which reads
// the same keys (untoldDeleteWay).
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
	untold := fmt.Errorf("whether a final manifest of upload %s is stored can't be told (HEAD s3://%s/%s: %w). A "+
		"final manifest another run of the upload wrote would name objects at this run's keys, so nothing was "+
		"deleted (#3137)", id, bucket, key, err)
	remedy := manifest.HeadUntoldRemedy(bucket, err)
	if why := p.keepForResume(ctx); why != nil {
		url := "s3://" + bucket + "/" + strings.TrimSuffix(manifest.UploadKey(p.config.S3Prefix, id, ""), "/")
		return fmt.Errorf("cleanup skipped: %w. What this run stored is left under %s/, with no local resume state on "+
			"this machine to resume it from: %v. Fix the local resume state directory first, ~/.cargoship/state "+
			"under HOME, so that a run can save its state and take the upload's lock. %s", untold, url, why,
			untoldDeleteWay(shellarg.Quote(url), id, remedy))
	}
	return fmt.Errorf("cleanup skipped: %w, and its partial manifest and local resume state are kept. A resume HEADs "+
		"the same keys before it writes anything: %s; then `cargoship resume %s` continues the upload", untold, remedy,
		shellarg.Quote(id))
}

// untoldDeleteWay is the way on from a check that can't tell whether a
// final manifest of upload id is stored, with no resume to continue the
// upload (#3155 review, round 2): the dry run of the delete of url, its
// uploads/<id>/, quoted for a shell, which reads the same keys, once remedy
// (manifest.HeadUntoldRemedy) lets it, and what it tells (DeleteDryRunWay).
func untoldDeleteWay(url, id, remedy string) string {
	return fmt.Sprintf("The delete's dry run reads the same keys: %s; then %s", remedy,
		DeleteDryRunWay("cargoship delete "+url+" --dry-run", "cargoship delete "+url, id))
}

// DeleteDryRunWay is the way on of a run of upload id that leaves what it
// stored, with no resume to continue the upload (#3155 review, round 2):
// check, the dry run of the delete of the upload's uploads/<id>/, lists what
// S3 holds of it, and del, that delete, deletes it. Both are commands quoted
// for a shell. A dry run that reads a final manifest of the upload, which
// another run of it wrote (#3137), says `Will delete upload: <id>`, and then
// nothing is to be deleted.
//
// Round 3, item C: delete deletes a completed upload at once, however
// recently it was written, so the way on no longer says that a recent one
// is refused: only one the dry run shows interrupted is deleted. A run of
// the upload under another home directory, on this host or another, that
// completes it between the dry run and the delete isn't fenced off by the
// lock of its runs under this state directory, which the delete holds
// (resume.UnderStateDir, #3210); #3112 closes that window.
func DeleteDryRunWay(check, del, id string) string {
	id = termsafe.Line(id)
	return fmt.Sprintf("run `%s` first: it lists what S3 holds of the upload, and deletes nothing. If it says `Will "+
		"delete upload: %s`, the upload is COMPLETED, as another run of it finished it: don't delete it. Only if it says "+
		"`Will delete interrupted upload: %s` or `Will delete upload with no manifest: %s`, delete what it lists, with "+
		"`%s`. A run of the upload on another host, or under another home directory on this one, can still complete it "+
		"between the dry run and the delete, a window #3112 closes", check, id, id, id, del)
}

// keepForResume saves what a resume of the upload reads, its partial
// manifest and its local resume state, for a cleanup that deleted nothing as
// it can't tell whether a final manifest is stored (#3137). The run's objects
// stay, and `cargoship resume` continues the upload from them. A fresh run
// with a cleanup saves neither as it fails (keepResumeState), and may not
// have saved them yet, as it saves them on an interval.
//
// #3155 review, round 2: it returns why no resume on this machine can
// continue the upload, nil when one can: the run holds no lock of the
// upload's runs, or its local resume state couldn't be saved, or isn't
// there once saved. Round 8: every run takes the lock, or is refused, so a
// run with a cleanup holds it.
func (p *Pipeline) keepForResume(ctx context.Context) error {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.interruptSaveBound())
	defer cancel()
	if p.config.EnablePartialManifest && p.manifestBuilder != nil {
		if err := p.savePartialManifest(saveCtx); err != nil {
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Warning: failed to save the partial manifest for resume: %v\n", err)
		}
	}
	var saveErr error
	if p.config.EnableLocalState && p.uploadState != nil {
		saveErr = p.saveLocalState()
	}
	switch {
	case len(p.uploadLocks) == 0:
		return errors.New("this run held no lock of the upload's runs (#3137), which a resume takes")
	case saveErr != nil:
		return fmt.Errorf("its local resume state couldn't be saved: %w", saveErr)
	case !resume.StateExists(p.config.UploadID):
		return errors.New("it saved no local resume state")
	}
	return nil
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
