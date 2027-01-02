package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/fsync"
	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// maxFailedCycleStates is how many failed cycles' resume states the agent
// keeps for a watch path while its cycles keep failing (#1907).
//
// A ghostship cycle that fails keeps what it stored, since the writer's role
// can't delete (fleet.WriterIAMPolicy), and so it keeps its resume state and
// the snapshot of the version it builds on, too (#1860, #1773). The agent
// never resumes one: each cycle starts afresh from the newest version, so a
// state is of use only to an operator's `cargoship resume`. On a flaky link
// they piled up until someone ran `cargoship resume clean`. Once a later
// cycle completes, resuming an older one would fork the dataset from a stale
// parent, so the agent retires them all then; while cycles keep failing, it
// keeps the newest few.
const maxFailedCycleStates = 3

// retireQuietPeriod is how recently a state may have been saved for the
// agent to leave it alone (#1924 review round 2). A resume in progress saves
// its state every 30 s (#1729): retired under it, the resume's next save
// writes the state back without its snapshot, and the agent retires it, and
// re-adds its upload, again. 15 minutes is 30 of those saves, so a resume
// that is running is never taken for an abandoned one, and it is the quiet
// period `cargoship delete` waits for an upload with no manifest. A cycle
// at the 5-minute default interval leaves a state older than that by about
// the third cycle after, the one that would retire it anyway while cycles
// keep failing, so the bound costs at most a cycle or so.
const retireQuietPeriod = 15 * time.Minute

// unfinishedRecheckBudget is how many unfinished uploads a check lists
// (#1924 review round 2): a check runs before a cycle, so a large list
// mustn't stall it. A check takes the next ones in turn, and moves them to
// the end of the list.
const unfinishedRecheckBudget = 25

// maxEmptyListPages is how many empty pages, each truncated, leftUnder
// follows before it gives up. A versioned or Object Lock bucket whose prefix
// holds delete markers can return such pages (#1924 review round 2).
const maxEmptyListPages = 100

// unfinishedUpload is the upload of a failed cycle whose resume state the
// agent retired (#1907), with objects left under it: billed until
// `cargoship delete` removes them, which finds them by listing (#1563).
type unfinishedUpload struct {
	UploadID  string    `json:"upload_id"`
	Bucket    string    `json:"bucket"`
	Prefix    string    `json:"prefix"`
	WriterID  string    `json:"writer_id"`
	Source    string    `json:"source"`
	RetiredAt time.Time `json:"retired_at"`
}

// unfinishedUploads is a writer's list of unfinished uploads, kept in the
// agent's local state directory, so a restart doesn't lose it.
type unfinishedUploads struct {
	path string // empty when the list is kept in memory only
	// writer is the writer whose list it is: recheck touches only its
	// entries. "" for any writer's.
	writer string
	// warn takes save's warning that the list's directory can't be made
	// private (#1440): the agent's logger's, or stderr's when nil. chmod is
	// os.Chmod but in tests. warnedNotPrivate is set once save warned, so an
	// agent warns once.
	warn             func(msg string)
	chmod            func(name string, mode os.FileMode) error
	warnedNotPrivate bool
	// fsync makes the file renamed into place survive a power loss (#2959);
	// a test replaces its calls.
	fsync   fsync.Ops
	Uploads []unfinishedUpload `json:"uploads"`
}

// unfinishedUploadsPath is where the agent keeps writerID's list: beside the
// resume state directory, in the volume a container keeps it in. #1924
// review round 2: one file per writer. Every agent on a host shared one, and
// each saved its own copy without reading the others', so the last to save
// dropped the uploads of every other writer.
func unfinishedUploadsPath(writerID string) (string, error) {
	id, err := pipeline.SanitizeWriterID(writerID)
	if err != nil {
		return "", err
	}
	dir, err := resume.GetStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(dir), "ghostship", id, "unfinished-uploads.json"), nil
}

// loadUnfinishedUploads reads writerID's list. One that doesn't parse is
// moved aside, so the uploads it names aren't lost to the next save, and the
// list starts empty; note says so.
func loadUnfinishedUploads(writerID string) (u *unfinishedUploads, note string, err error) {
	path, err := unfinishedUploadsPath(writerID)
	if err != nil {
		return nil, "", fmt.Errorf("find the list of unfinished uploads: %w", err)
	}
	u, note, err = loadUnfinishedUploadsAt(path)
	if u != nil {
		u.writer = writerID
	}
	return u, note, err
}

// loadUnfinishedUploadsAt is loadUnfinishedUploads of the list at path.
func loadUnfinishedUploadsAt(path string) (u *unfinishedUploads, note string, err error) {
	u = &unfinishedUploads{path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return u, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("read the list of unfinished uploads: %w", err)
	}
	if jerr := json.Unmarshal(data, u); jerr != nil {
		aside := fmt.Sprintf("%s.unreadable-%d", path, time.Now().Unix())
		if rerr := os.Rename(path, aside); rerr != nil {
			return nil, "", fmt.Errorf("the list of unfinished uploads %s doesn't parse (%v), and can't be moved aside: %w",
				path, jerr, rerr)
		}
		u.Uploads = nil
		return u, fmt.Sprintf("the list of unfinished uploads %s doesn't parse (%v); it was moved to %s, and the "+
			"uploads it names are no longer reported", path, jerr, aside), nil
	}
	return u, "", nil
}

// save writes the list atomically. #1440: the list names each upload's
// bucket, prefix and source, so its directory is the user's alone, as the
// resume state's is: one an older version made 0755 is tightened. One whose
// mode can't be set doesn't fail the save; once the list is saved, the agent
// warns, once, that other users may read it.
func (u *unfinishedUploads) save() error {
	if u.path == "" {
		return nil
	}
	dir := filepath.Dir(u.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("save the list of unfinished uploads: %w", err)
	}
	chmod := u.chmod
	if chmod == nil {
		chmod = os.Chmod
	}
	notPrivate := chmod(dir, 0o700)
	data, err := json.MarshalIndent(u, "", "  ")
	if err != nil {
		return fmt.Errorf("save the list of unfinished uploads: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(u.path), filepath.Base(u.path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("save the list of unfinished uploads: %w", err)
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	// Strict, as v0.55.0 synced it: a filesystem that can't sync the list
	// fails the save (#2959).
	if serr := u.fsync.SyncFileStrict(f); werr == nil {
		werr = serr
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp, u.path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("save the list of unfinished uploads to %s: %w", u.path, werr)
	}
	// #2959: and the directory, or a power loss can bring back the list
	// before it. Best-effort once the list is in place (#2960 review round
	// 2): a warning, and the one of a loose mode is still given.
	dirErr := u.fsync.SyncDir(dir)
	if notPrivate != nil && !u.warnedNotPrivate {
		u.warnedNotPrivate = true
		u.warning(fmt.Sprintf("the list of unfinished uploads %s is saved, but other users of this machine may be able to "+
			"read it, with each upload's bucket, prefix and source: %v. Make %s yours alone, mode 0700", u.path, notPrivate, dir))
	}
	if dirErr != nil {
		u.warning(fmt.Sprintf("the list of unfinished uploads %s is saved, but its directory couldn't be synced, so a "+
			"power loss may bring back the list before it: %v", u.path, dirErr))
	}
	return nil
}

// warning gives msg to u.warn, or to stderr when it is nil.
func (u *unfinishedUploads) warning(msg string) {
	if u.warn != nil {
		u.warn(msg)
		return
	}
	_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Warning: %s\n", msg)
}

// add records retired uploads, once each, and saves the list. On an error
// the list in memory holds them, but the file doesn't.
func (u *unfinishedUploads) add(retired ...unfinishedUpload) error {
	before := len(u.Uploads)
	for _, r := range retired {
		if !slices.ContainsFunc(u.Uploads, func(o unfinishedUpload) bool { return o.same(r) }) {
			u.Uploads = append(u.Uploads, r)
		}
	}
	if err := u.save(); err != nil {
		u.Uploads = u.Uploads[:before]
		return err
	}
	return nil
}

// has reports whether r is recorded.
func (u *unfinishedUploads) has(r unfinishedUpload) bool {
	return slices.ContainsFunc(u.Uploads, func(o unfinishedUpload) bool { return o.same(r) })
}

// drop removes r and saves the list (#1924 review round 4). On an error the
// list in memory has dropped it, but the file still holds it.
func (u *unfinishedUploads) drop(r unfinishedUpload) error {
	u.Uploads = slices.DeleteFunc(u.Uploads, func(o unfinishedUpload) bool { return o.same(r) })
	return u.save()
}

// same reports whether o and r are one upload.
func (o unfinishedUpload) same(r unfinishedUpload) bool {
	return o.UploadID == r.UploadID && o.Bucket == r.Bucket && manifest.NormalizePrefix(o.Prefix) == manifest.NormalizePrefix(r.Prefix)
}

// forWriter returns the unfinished uploads of writer writerID, newest first,
// at most fleet.MaxUnfinishedUploads of them, and how many there are, for
// its heartbeat.
func (u *unfinishedUploads) forWriter(writerID string) (ids []string, count int) {
	var mine []unfinishedUpload
	for _, r := range u.Uploads {
		if r.WriterID == writerID {
			mine = append(mine, r)
		}
	}
	slices.SortStableFunc(mine, func(a, b unfinishedUpload) int { return b.RetiredAt.Compare(a.RetiredAt) })
	for i, r := range mine {
		if i == fleet.MaxUnfinishedUploads {
			break
		}
		ids = append(ids, r.UploadID)
	}
	return ids, len(mine)
}

// objectLister is the listing leftUnder makes.
type objectLister interface {
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
}

// recheck lists the next unfinishedRecheckBudget of the writer's unfinished
// uploads, with client, the agent's, whatever bucket each is in, and drops
// one that nothing is left under, or that has a final manifest now, as when
// an operator resumed it: it is a version, not something left behind. One
// whose listing fails is kept. #1924 review round 2: one whose bucket no
// watch path names any longer, as after a watch path was removed or moved,
// was never checked; it is listed the same way. The ones checked move to
// the end of the list, which is saved.
func (u *unfinishedUploads) recheck(ctx context.Context, client objectLister) (dropped int, errs []error) {
	if client == nil || len(u.Uploads) == 0 {
		return 0, nil
	}
	var rest, checked []unfinishedUpload
	for _, r := range u.Uploads {
		if (u.writer != "" && r.WriterID != u.writer) || len(checked) == unfinishedRecheckBudget {
			rest = append(rest, r)
			continue
		}
		left, err := leftUnder(ctx, client, r.Bucket, r.Prefix, r.UploadID)
		if err != nil {
			errs = append(errs, err)
		}
		if left || err != nil {
			checked = append(checked, r)
			continue
		}
		dropped++
	}
	u.Uploads = append(rest, checked...)
	if err := u.save(); err != nil {
		errs = append(errs, err)
	}
	return dropped, errs
}

// leftUnder reports whether upload id under prefix has objects left and no
// final manifest: what a failed cycle leaves. The writer's role may list
// its own prefix. #1924 review round 2: an empty page that is truncated
// isn't the end of the listing, as a versioned or Object Lock bucket with
// delete markers under the prefix can return; it follows the token.
func leftUnder(ctx context.Context, client objectLister, bucket, prefix, id string) (bool, error) {
	under := manifest.UploadsPrefix(prefix) + id + "/"
	found, err := firstKeys(ctx, client, bucket, under, 1)
	if err != nil || len(found) == 0 {
		return false, err
	}
	manifests, err := firstKeys(ctx, client, bucket, under+"manifest.", 1000)
	if err != nil {
		return false, err
	}
	for _, key := range manifests {
		switch strings.TrimPrefix(key, under) {
		case manifest.ManifestFileNameGZ, manifest.ManifestFileName,
			manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName:
			return false, nil
		}
	}
	return true, nil
}

// firstKeys lists the keys under prefix until it has at least n or the
// listing ends, following the token past empty pages, at most
// maxEmptyListPages of them.
func firstKeys(ctx context.Context, client objectLister, bucket, prefix string, n int32) ([]string, error) {
	in := &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix), MaxKeys: aws.Int32(n)}
	var keys []string
	for empty := 0; ; {
		out, err := s3list.ListObjectsV2(ctx, client, in)
		if err != nil {
			return nil, fmt.Errorf("list s3://%s/%s: %w", bucket, prefix, err)
		}
		for _, o := range out.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
		if len(keys) >= int(n) || !aws.ToBool(out.IsTruncated) || aws.ToString(out.NextContinuationToken) == "" {
			return keys, nil
		}
		if len(out.Contents) == 0 {
			if empty++; empty == maxEmptyListPages {
				return nil, fmt.Errorf("list s3://%s/%s: %d empty pages, each truncated", bucket, prefix, empty)
			}
		}
		in.ContinuationToken = out.NextContinuationToken
	}
}

// isFailedCycleStateOf reports whether s is the resume state of a failed
// ghostship cycle of p's watch path: this writer's, under the same bucket and
// prefix, of the same source directory, which a dataset belongs to (#1359),
// and not completed. A state of a cycle before v0.52.0 records no cycle, so
// it is left alone, as is every state of an upload or a sync.
func isFailedCycleStateOf(s resume.StateSummary, p syncRunParams) bool {
	if s.Cycle != resume.CycleGhostship || s.Completed {
		return false
	}
	return s.WriterID == p.writerID && s.Bucket == p.bucket &&
		manifest.NormalizePrefix(s.Prefix) == manifest.NormalizePrefix(p.prefix) && sameSourceDir(s.SourceDir, p.sourcePath)
}

// sameSourceDir reports whether a and b are one directory once made
// absolute and cleaned.
func sameSourceDir(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	return errA == nil && errB == nil && absA == absB
}

// cycleRun is a watch path's cycle, for retireFailedCycles: its params, as
// the cycle ran, and whether it completed.
type cycleRun struct {
	p         syncRunParams
	completed bool
}

// failedCycleStates are the resume states an agent lists once a cycle
// (#1924 review round 2): it listed and parsed every state, a pile saved
// before v0.52.0 included, for each watch path, each cycle.
type failedCycleStates struct {
	all []resume.StateSummary // newest first
}

// listFailedCycleStates lists the states for a cycle, and the state files it
// couldn't read, for the cycle's log (#1906).
func listFailedCycleStates() (*failedCycleStates, []resume.SkippedState, error) {
	all, skipped, err := resume.ListStateSummaries()
	if err != nil {
		return nil, nil, fmt.Errorf("list the resume states of failed cycles: %w", err)
	}
	return &failedCycleStates{all: all}, skipped, nil
}

// logSkippedState logs s, a local resume state listFailedCycleStates
// skipped, once a cycle (#1906). #3166 review round 3: one the format floor
// refused is named so, with its file and the way on from it
// (resume.FloorRefusal), as every command names it, not as one that can't
// be read.
func logSkippedState(logger *slog.Logger, s resume.SkippedState) {
	if refused := resume.FloorRefusal(s.UploadID, s.Err); refused != nil {
		logger.Warn("the format floor refused a local resume state, so it is skipped", "upload_id", s.UploadID,
			"err", refused)
		return
	}
	logger.Warn("a local resume state can't be read, so it is skipped", "upload_id", s.UploadID, "err", s.Err)
}

// of returns the failed cycles' states of p's watch path, newest first.
func (f *failedCycleStates) of(p syncRunParams) []resume.StateSummary {
	var mine []resume.StateSummary
	for _, s := range f.all {
		if isFailedCycleStateOf(s, p) {
			mine = append(mine, s)
		}
	}
	return mine
}

// held is how many failed cycles' states of writer writerID are left, for
// its heartbeat (#1907).
func (f *failedCycleStates) held(writerID string) int {
	n := 0
	for _, s := range f.all {
		if s.Cycle == resume.CycleGhostship && !s.Completed && s.WriterID == writerID {
			n++
		}
	}
	return n
}

// forget drops id, whose state is removed.
func (f *failedCycleStates) forget(id string) {
	f.all = slices.DeleteFunc(f.all, func(s resume.StateSummary) bool { return s.UploadID == id })
}

// retireCycleStates removes the resume states, with their parent snapshots,
// of r's failed cycles (#1907): every one when the cycle completed, else all
// but the newest maxFailedCycleStates, the one that just failed among them.
// A state saved within retireQuietPeriod of now is kept. The upload of each
// that stored anything is added to unfinished, since what is left under it
// is billed until it is deleted, and it returns those it retired. A state it can't
// remove is kept, and named in errs; its upload stays recorded. An upload a
// listing of which fails, before the state is removed or after, stays
// recorded, isn't among those it returns, which retireFailedCycles advises a
// delete of, and the failure is named in errs (the #3177 review, round 3,
// 3). A dry run
// retires nothing: it stores nothing, so its completing says nothing of the
// failed cycles before it.
//
// #1924 review round 2: the upload is listed and saved first, and the state
// removed after. The state went first, so an agent stopped between the two
// lost the record of the upload, and a list it couldn't save dropped it. An
// upload whose list can't be saved keeps its state. #3170 review, round 7,
// finding 6: each is removed holding the lock of its upload's runs
// (retireState).
func retireCycleStates(ctx context.Context, r cycleRun, states *failedCycleStates, unfinished *unfinishedUploads,
	now time.Time, deleteState func(string) error) (retired []unfinishedUpload, errs []error) {
	if r.p.dryRun {
		return nil, nil
	}
	spare := maxFailedCycleStates
	if r.completed {
		spare = 0
	}
	failed := states.of(r.p)
	if len(failed) <= spare {
		return nil, nil
	}
	for _, s := range failed[spare:] {
		if now.Sub(quietSince(s)) < retireQuietPeriod {
			continue // a resume of it may be running, or its manifest's write land
		}
		// A cycle that stored nothing leaves nothing to delete. One whose
		// listing fails is recorded, and checked again later (recheck). The
		// #3177 review, round 3, 3: with no delete advised for it, as no
		// listing has seen what it left, and the failure named in errs.
		left, lerr := leftUnder(ctx, r.p.s3Client, s.Bucket, s.Prefix, s.UploadID)
		recorded := lerr != nil || left
		errs = appendUnchecked(errs, s.UploadID, lerr)
		up := unfinishedUpload{UploadID: s.UploadID, Bucket: s.Bucket, Prefix: s.Prefix, WriterID: s.WriterID,
			Source: s.SourceDir, RetiredAt: now}
		added := recorded && !unfinished.has(up)
		if recorded {
			if err := unfinished.add(up); err != nil {
				errs = append(errs, fmt.Errorf("keep the resume state of failed cycle %s, whose upload can't be recorded: %w",
					s.UploadID, err))
				continue
			}
		}
		removed, rerrs := retireState(s.UploadID, now, deleteState, unfinished, up, added)
		errs = append(errs, rerrs...)
		if !removed {
			continue
		}
		states.forget(s.UploadID)
		if left && stillLeft(ctx, r.p.s3Client, up, unfinished, &errs) {
			retired = append(retired, up)
		}
	}
	return retired, errs
}

// retireState removes the state of failed cycle id with deleteState, and
// the parent snapshot beside it, holding the lock of its runs (#3170
// review, round 7, finding 6). The retire removed it with no lock, so a
// `cargoship resume` of it that was going lost its state, and a crashed
// cycle's lock file was left for good. One a run holds is a run's that is
// going: it is kept, and the error says a later cycle retires it. One whose
// lock it can't take is kept, as whether a run holds it can't be told, and
// so is one keptSince keeps, read again holding the lock; for each, up, its
// upload, is dropped from unfinished when the retire recorded it (added).
// The lock file goes only with a state confirmed removed: every other way
// out unlocks it, and keeps the file. It reports whether it removed the
// state, and the errors of what it kept.
func retireState(id string, now time.Time, deleteState func(string) error, unfinished *unfinishedUploads,
	up unfinishedUpload, added bool) (removed bool, errs []error) {
	l, why, err := lockFailedState(id)
	if why != "" {
		return false, appendNonNil(nil, err, unrecordKept(unfinished, up, added, why))
	}
	release := l.Unlock // nil-safe: no state directory, so no lock file to take
	defer func() { _ = release() }()
	if kept, why, err := keptSince(id, now); kept {
		return false, appendNonNil(nil, err, unrecordKept(unfinished, up, added, why))
	}
	if err := deleteState(id); err != nil {
		return false, notRetired(unfinished, up, added, err)
	}
	release = l.Release // the state is gone, and its lock file goes with it
	return true, nil
}

// lockFailedState takes the lock of failed cycle id's runs, as a run takes
// it, making no state directory (resume.LockUploadExisting). why is "" when
// the retire may remove the state: the lock taken, or none to take, there
// being no state directory. Otherwise it is why the state is kept, and err
// names it.
func lockFailedState(id string) (l *resume.UploadLock, why string, err error) {
	l, err = resume.LockUploadExisting(id)
	var locked *resume.UploadLockedError
	var noDir *resume.NoStateDirError
	switch {
	case err == nil:
		return l, "", nil
	case errors.As(err, &noDir):
		return nil, "", nil
	case errors.As(err, &locked):
		return nil, "whose state a run holds", fmt.Errorf("keep the resume state of failed cycle %s: a run of it %s "+
			"is going, as %s holds the lock of its runs, %s; a later cycle retires it once that run is over", id,
			locked.StateDir(), locked.Holder(), locked.Path)
	}
	return nil, "whose state's lock can't be taken", fmt.Errorf("keep the resume state of failed cycle %s: the lock "+
		"of its runs %s can't be taken, so whether a run of it is going can't be told: %w", id,
		resume.UnderThisStateDir(), err)
}

// keptSince reads the state of failed cycle id again just before its
// removal, and reports whether the retire keeps it, why, and the error that
// names it. #1924 review round 4 (L1): a resume may have saved the state
// while its upload was listed and recorded, and one saved since within
// retireQuietPeriod of now is kept. #3170 review, round 3: so is one that
// read can't use, whatever the reason but none there (keep.MustKeep), and
// the error names it with the way on: it was removed on any failure of the
// read.
func keptSince(id string, now time.Time) (kept bool, why string, err error) {
	fresh, ferr := resume.LoadStateSummary(id)
	switch {
	case keep.MustKeep(ferr):
		return true, "whose state is kept", fmt.Errorf("retire the resume state of failed cycle %s: %w", id,
			resume.KeptState(id, "removed", ferr))
	case ferr == nil && now.Sub(quietSince(fresh)) < retireQuietPeriod:
		return true, "whose state a resume saved since", nil
	}
	return false, "", nil
}

// unrecordKept drops up, the upload of a failed cycle whose state the
// retire keeps, why, from unfinished when the retire recorded it (added),
// and returns the error of that, or nil.
func unrecordKept(unfinished *unfinishedUploads, up unfinishedUpload, added bool, why string) error {
	if !added {
		return nil
	}
	if err := unfinished.drop(up); err != nil {
		return fmt.Errorf("the upload of failed cycle %s, %s, stays recorded as unfinished: %w", up.UploadID, why, err)
	}
	return nil
}

// notRetired is the errors of the state of a failed cycle, up's, that the
// retire couldn't remove, err. #3170 review, round 3: one the removal kept
// (keep.ErrKept), as the parent snapshot beside it keeps it, drops its
// upload from unfinished too, when the retire recorded it (added), as for a
// state kept before the removal.
func notRetired(unfinished *unfinishedUploads, up unfinishedUpload, added bool, err error) []error {
	var derr error
	if errors.Is(err, keep.ErrKept) {
		derr = unrecordKept(unfinished, up, added, "whose state is kept")
	}
	return appendNonNil(nil, derr, fmt.Errorf("retire the resume state of failed cycle %s: %w", up.UploadID, err))
}

// appendNonNil appends to errs each of more that isn't nil.
func appendNonNil(errs []error, more ...error) []error {
	for _, err := range more {
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// quietSince is when s, a failed cycle's state, last showed a sign of life:
// its last save, or the end of the cycle whose final manifest's write S3 may
// yet store, whichever is later (the #3177 review, round 2, 6). LastSave
// comes before that write, so a write that began after it and landed after
// retireQuietPeriod of it had its upload recorded as unfinished, and a delete
// of it advised, before its manifest was stored.
func quietSince(s resume.StateSummary) time.Time {
	if s.ManifestMayLandAt.After(s.LastSave) {
		return s.ManifestMayLandAt
	}
	return s.LastSave
}

// stillLeft reports whether upload up, whose state retireCycleStates just
// retired, still has objects left and no final manifest, checked just
// before it is retired with a delete advised for it: a write S3 got and
// stored late may have stored its manifest since the first check (the #3177
// review, round 2, 6). One that is complete now is dropped from unfinished,
// and a drop that fails is added to errs.
//
// Round 3, 3: a check that fails is no sign that anything is left, so it is
// false, with the failure added to errs: up stays recorded as unfinished,
// with no delete advised, until a later cycle's recheck lists it. It counted
// as no manifest found, so a first check and this one that both failed
// advised a delete of an upload no listing had seen, which may be a complete
// version.
func stillLeft(ctx context.Context, client objectLister, up unfinishedUpload, unfinished *unfinishedUploads,
	errs *[]error) bool {
	left, err := leftUnder(ctx, client, up.Bucket, up.Prefix, up.UploadID)
	switch {
	case err != nil:
		*errs = appendUnchecked(*errs, up.UploadID, err)
		return false
	case left:
		return true
	}
	if derr := unfinished.drop(up); derr != nil {
		*errs = append(*errs, fmt.Errorf("the upload of failed cycle %s, whose manifest was stored since, stays "+
			"recorded as unfinished: %w", up.UploadID, derr))
	}
	return false
}

// appendUnchecked adds to errs, when err, the failure of a listing of what
// failed cycle id left, is one, that its upload stays recorded as
// unfinished with no delete advised for it (the #3177 review, round 3, 3).
func appendUnchecked(errs []error, id string, err error) []error {
	if err == nil {
		return errs
	}
	return append(errs, fmt.Errorf("list what failed cycle %s left: %w; its upload stays recorded as unfinished, "+
		"with no delete advised for it, until a later cycle lists it", id, err))
}

// retireFailedCycles runs retireCycleStates for each of a cycle's runs, logs
// what it retired with the delete that removes what those cycles stored,
// and adds their uploads to unfinished, for the heartbeat (#1907). #3170
// review, round 4, finding 4: and logs the note of a parent snapshot a
// retire removed with its state (resume.DeleteStateNoting), this release's
// own older form or a damaged one, which went to stderr unlogged. Round 7:
// as the cycle's heartbeat says it (noteText), and a snapshot it couldn't
// remove as a warning, under a field of its own.
func retireFailedCycles(ctx context.Context, logger *slog.Logger, runs []cycleRun, states *failedCycleStates,
	unfinished *unfinishedUploads) {
	for _, r := range runs {
		var notes, warnings strings.Builder
		retired, errs := retireCycleStates(ctx, r, states, unfinished, time.Now(), func(id string) error {
			return resume.DeleteStateNoting(id, resume.Notes{Replaced: &notes, Warnings: &warnings})
		})
		srcLog := logger.With("source", r.p.sourcePath, "dest", fmt.Sprintf("s3://%s/%s", r.p.bucket, r.p.prefix))
		for _, err := range errs {
			srcLog.Warn("failed cycle state", "err", err)
		}
		for line := range strings.Lines(notes.String()) {
			srcLog.Warn("failed cycle state", "note", noteText(line))
		}
		for line := range strings.Lines(warnings.String()) {
			srcLog.Warn("failed cycle state", "warning", strings.TrimPrefix(noteText(line), "Warning: "))
		}
		if len(retired) == 0 {
			continue
		}
		ids := make([]string, 0, len(retired))
		for _, up := range retired {
			ids = append(ids, up.UploadID)
		}
		srcLog.Warn("retired the resume states of failed cycles; what they stored stays billed until it is deleted",
			"uploads", ids, "delete", fmt.Sprintf("cargoship delete s3://%s/%s<upload-id>", r.p.bucket,
				manifest.UploadsPrefix(r.p.prefix)))
	}
}

// recheckUnfinished drops the unfinished uploads nothing is left under, with
// client, the agent's, and logs what it couldn't check.
func recheckUnfinished(ctx context.Context, logger *slog.Logger, unfinished *unfinishedUploads, client objectLister) {
	if len(unfinished.Uploads) == 0 {
		return
	}
	dropped, errs := unfinished.recheck(ctx, client)
	for _, err := range errs {
		logger.Warn("unfinished uploads", "err", err)
	}
	if dropped > 0 {
		logger.Info("unfinished uploads deleted or finished since", "dropped", dropped, "left", len(unfinished.Uploads))
	}
}
