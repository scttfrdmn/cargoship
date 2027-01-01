// Package restore provides restore job persistence for tracking long-running
// S3 Glacier/Deep Archive restoration requests across sessions (Issue #202).
package restore

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/fsync"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
)

// JobStatus represents the lifecycle state of a restore job.
type JobStatus string

const (
	// JobStatusPendingGlacier means Glacier restore has been requested but is
	// not yet complete — objects are not yet downloadable.
	JobStatusPendingGlacier JobStatus = "pending_glacier"
	// JobStatusReady means all Glacier objects are accessible and the job can
	// be downloaded.
	JobStatusReady JobStatus = "ready"
	// JobStatusDownloading means the download is currently in progress.
	JobStatusDownloading JobStatus = "downloading"
	// JobStatusComplete means all files have been written to the output directory.
	JobStatusComplete JobStatus = "complete"
	// JobStatusFailed means the job encountered an unrecoverable error.
	JobStatusFailed JobStatus = "failed"
)

// SelectionCriteria records which files in the manifest were targeted.
type SelectionCriteria struct {
	Hash      string   `json:"hash,omitempty"`
	FilePaths []string `json:"file_paths,omitempty"`
	GitCommit string   `json:"git_commit,omitempty"`
	DVCStage  string   `json:"dvc_stage,omitempty"`
}

// Job represents a single restore operation, including its Glacier state and
// the information needed to resume or download it later.
type Job struct {
	// Floor is the format floor's marker (#3166): Save writes floor.Mark,
	// and a job without it, which a release before v0.58.0 saved, is
	// refused.
	Floor string `json:"format_floor"`
	// ID is a random 8-hex-byte identifier, e.g. "a3f2c1d4e5b6a7f8".
	ID string `json:"id"`
	// Status is the current lifecycle state.
	Status JobStatus `json:"status"`
	// S3URL is the original source URL (e.g. "s3://bucket/uploads/abc123").
	S3URL string `json:"s3_url"`
	// OutputDir is the local destination directory, absolute since #917. A job
	// saved by an earlier version may hold a relative path, which is ambiguous.
	OutputDir string `json:"output_dir"`
	// Prefix and UploadID are the resolved location of the upload to restore
	// (#917), so a --dataset-id restore downloads the version it selected.
	// Empty in jobs saved before #917, which fall back to parsing S3URL.
	Prefix   string `json:"prefix,omitempty"`
	UploadID string `json:"upload_id,omitempty"`
	// Flatten and NoVerify repeat the restore's --flatten and --no-verify (#917).
	Flatten  bool `json:"flatten,omitempty"`
	NoVerify bool `json:"no_verify,omitempty"`
	// NewestNameWins repeats the restore's --newest-name-wins (#1433).
	NewestNameWins bool `json:"newest_name_wins,omitempty"`
	// KeepCopies repeats the restore's --keep-copy (#1972): the copies to
	// write of files one version records under two spellings of its source
	// root. A download that passes its own replaces them.
	KeepCopies []string `json:"keep_copies,omitempty"`
	// AllowRelocated repeats the restore's --allow-relocated (#1619): the
	// upload is a copy or a move of another, read from its own objects.
	AllowRelocated bool `json:"allow_relocated,omitempty"`
	// AllowMixedRoots repeats the restore's --allow-mixed-roots (#1713): the
	// version's files don't share one source root, and it is restored anyway.
	// A job saved before v0.52.0 doesn't record it, so its download of such a
	// version is refused unless that download passes the flag.
	AllowMixedRoots bool `json:"allow_mixed_roots,omitempty"`
	// TrustPlaintext repeats the restore's --trust-plaintext-manifest (#1560,
	// #2214): a plaintext manifest over data under a KMS key is read. A job
	// saved before v0.53.0 doesn't record it, so its download refuses such a
	// manifest, and leaves the job ready, unless that download passes the
	// flag.
	TrustPlaintext bool `json:"trust_plaintext_manifest,omitempty"`
	// TrustManifestKeys repeats the restore's --trust-manifest-key (#2300):
	// an encrypted manifest sealed under one of these KMS keys is read though
	// the version it builds on, or its data, is under another. A job saved
	// without it refuses such a manifest, and stays ready, unless its
	// download passes the flag.
	TrustManifestKeys []string `json:"trust_manifest_keys,omitempty"`
	// Overwrite and SkipExisting repeat the restore's --overwrite and
	// --skip-existing (#2128): what its download does with a file already
	// at the destination. A download that passes either flag replaces them.
	// A job saved before v0.52.0 records neither, so its download does as
	// before: it applies its own flag, or else refuses such a file.
	Overwrite    bool `json:"overwrite,omitempty"`
	SkipExisting bool `json:"skip_existing,omitempty"`
	// Region is the AWS region of the bucket.
	Region string `json:"region"`
	// Selection records what was targeted in the manifest.
	Selection SelectionCriteria `json:"selection"`
	// Tier is the Glacier retrieval tier used.
	Tier string `json:"tier"`
	// RestoreDays is how long the restored copy will remain available.
	RestoreDays int32 `json:"restore_days"`
	// ChunkKeys are the S3 object keys that needed Glacier restoration.
	ChunkKeys []string `json:"chunk_keys"`
	// RefusedChunkKeys are the objects the restore didn't retrieve or price,
	// as a read of each would be refused (#1560, #2148): archived ones, and
	// ones in GLACIER_IR or an IA class, whose reads S3 bills (#2458). The
	// download judges them again, so their files fail with the refusal, not
	// as objects S3 can't serve yet, and no request is sent for them. A job
	// saved before v0.54.0 doesn't record them: its restore retrieved them.
	RefusedChunkKeys []string `json:"refused_chunk_keys,omitempty"`
	// ReadClasses is the storage class S3 named for each of ChunkKeys when
	// the restore priced their retrieval ("" for STANDARD). The download
	// reads no object S3 bills each GB read of whose read the restore didn't
	// price, as it was in another class then, or left out (#2465 review, N1,
	// N3): the read would spend past the restore's --max-restore-cost. A job
	// saved before v0.54.0 doesn't record it, so its download reads as
	// before.
	ReadClasses map[string]string `json:"read_classes,omitempty"`
	// MaxRestoreCost is the restore's --max-restore-cost in USD, 0 when it
	// was given none (#2465 review, round 2's N1). With ReadClasses, the
	// download withholds the reads the restore didn't price only when the
	// restore had a cap; without one, it makes them, and says what S3 bills.
	MaxRestoreCost float64 `json:"max_restore_cost,omitempty"`
	// Bucket is the S3 bucket (parsed from S3URL for convenience).
	Bucket string `json:"bucket"`
	// EstimatedCostUSD is the approximate retrieval fee.
	EstimatedCostUSD float64 `json:"estimated_cost_usd,omitempty"`
	// CreatedAt is when the restore request was submitted.
	CreatedAt time.Time `json:"created_at"`
	// ReadyAt is when all chunks became accessible (set on transition to Ready).
	ReadyAt *time.Time `json:"ready_at,omitempty"`
	// CompletedAt is when the download finished.
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	// Error holds the last error message if Status == JobStatusFailed.
	Error string `json:"error,omitempty"`
	// FilesRestored is populated after a successful download.
	FilesRestored int64 `json:"files_restored,omitempty"`
	// BytesWritten is populated after a successful download.
	BytesWritten int64 `json:"bytes_written,omitempty"`
}

// Store manages restore job persistence in a directory on disk.
type Store struct {
	dir string
	// fsync makes a job file renamed into place survive a power loss
	// (#3006); a test replaces its calls.
	fsync fsync.Ops
}

// UnreadableJob is a job file in the store that can't be read (#3006).
type UnreadableJob struct {
	// ID is the job ID the file is named for.
	ID string
	// Path is the job file.
	Path string
	// Err is why it can't be read: the OS's error reading it, or, when Torn,
	// the error parsing what it holds.
	Err error
	// Torn is whether the file was read and isn't a whole job's JSON, as a
	// save before v0.57.0 that a crash cut short leaves it. A file that
	// can't be read at all, as one another user's restore saved, isn't
	// (#3006 review, item 2): it may be a valid pending job's.
	Torn bool
	// Size and ModTime are the torn file's, to tell which restore it was;
	// ModTime is zero when the file couldn't be statted.
	Size    int64
	ModTime time.Time
}

// UnreadableJobsError is the error of List, and of Load, when a job file
// can't be read (#3006). List skipped such a file without a word, so a job
// a crash tore while it was saved vanished from `restore jobs list` and
// `restore jobs check`, with the Glacier retrieval it tracks requested, and
// billed. List returns the jobs it reads with it.
type UnreadableJobsError struct {
	// Files are the job files that can't be read, in name order.
	Files []UnreadableJob
}

// Error names each file and why it can't be read, and says what to do.
func (e *UnreadableJobsError) Error() string {
	return e.text(func(s string) string { return s })
}

// On returns e as it is shown on w, where the CLI prints it: each file's ID
// and path, and the error it got reading it, which an OS error names the
// path in, as termsafe.LineFor(w, ...) returns them (#3008). Where w is
// terminal-safe, as stderr always is, a newline or a tab in a name is
// written as an escape, and starts no line of its own. errors.As finds e in
// it.
func (e *UnreadableJobsError) On(w io.Writer) error {
	return &shownJobsError{e: e, w: w}
}

// shownJobsError is UnreadableJobsError.On's error.
type shownJobsError struct {
	e *UnreadableJobsError
	w io.Writer
}

func (s *shownJobsError) Error() string {
	return s.e.text(func(v string) string { return termsafe.LineFor(s.w, v) })
}

func (s *shownJobsError) Unwrap() error { return s.e }

// text is Error's text, with each name, and each error, which may hold one,
// as name returns it.
//
// #3166 review round 8, rule F: it states each way on from the format
// floor's refusals once (floor.List), one that more than one file gives
// after them all.
func (e *UnreadableJobsError) text(name func(string) string) string {
	errs := make([]error, len(e.Files))
	for i, f := range e.Files {
		errs[i] = f.Err
	}
	refusals, after := floor.List(errs, len(errs))
	descs := make([]string, len(e.Files), len(e.Files)+len(after))
	for i, f := range e.Files {
		descs[i] = f.describe(name)
		if floorRefused(f.Err) {
			descs[i] = name(refusals[i]) // #3166: it names the job and its file
		}
	}
	for _, w := range after {
		descs = append(descs, strings.ToUpper(w[:1])+w[1:])
	}
	if len(descs) == 1 {
		return descs[0]
	}
	return fmt.Sprintf("%d restore jobs can't be read. %s", len(e.Files), strings.Join(descs, ". "))
}

// floorRefused reports whether err is the format floor's refusal (#3166).
func floorRefused(err error) bool {
	return errors.Is(err, floor.ErrBelow) || errors.Is(err, floor.ErrNewer)
}

// describe says why f can't be read and what to do, with its ID, its path
// and its error as name returns them. Only a torn file is blamed on a torn
// write, with advice to remove it once its restore is saved again (#3006
// review, item 2). Every file was, so one the user may not read, as `sudo
// cargoship restore` saves it, was to be removed, a valid pending job with
// it, and its retrieval paid for again.
func (f UnreadableJob) describe(name func(string) string) string {
	why := name(fmt.Sprint(f.Err))
	if floorRefused(f.Err) {
		return why // #3166: it names the job and its file
	}
	if !f.Torn {
		return fmt.Sprintf("restore job %s can't be read from %s: %s. Don't remove it: it may be a pending job's, "+
			"whose Glacier retrieval was requested, and billed. Check the file's owner and permissions: a restore run "+
			"as another user, as with sudo, saves its job readable by that user alone (mode 0600), so read the job "+
			"as that user, or make the file yours", name(f.ID), name(f.Path), why)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "restore job %s can't be read from %s, which isn't a whole job (%s)", name(f.ID), name(f.Path), why)
	if !f.ModTime.IsZero() {
		fmt.Fprintf(&b, ": %d bytes, last written %s", f.Size, f.ModTime.UTC().Format("2006-01-02 15:04:05 UTC"))
	}
	fmt.Fprintf(&b, ". A release before v0.57.0 wrote each job file in place, so a crash or a power loss while it "+
		"saved one could tear it (#3006). To tell which restore it tracked: that restore printed \"Restore job "+
		"saved: %s\", and the file's start may still show its s3_url and output_dir. The Glacier retrieval such a "+
		"job tracks may have been requested, and billed: run that restore again, which saves a new job and "+
		"requests the retrieval only of the objects S3 has neither restored nor under way, then remove the file", name(f.ID))
	return b.String()
}

// notAJobError is read's error for a job file it read whose bytes aren't a
// job's JSON: a torn write (#3006 review, item 2).
type notAJobError struct{ err error }

func (e *notAJobError) Error() string { return e.err.Error() }
func (e *notAJobError) Unwrap() error { return e.err }

// unreadable is the UnreadableJob of id, whose read failed with err.
func (s *Store) unreadable(id string, err error) UnreadableJob {
	u := UnreadableJob{ID: id, Path: s.jobPath(id), Err: err}
	var torn *notAJobError
	if errors.As(err, &torn) {
		u.Torn, u.Err = true, torn.err
		if fi, serr := os.Stat(u.Path); serr == nil {
			u.Size, u.ModTime = fi.Size(), fi.ModTime()
		}
	}
	return u
}

// DefaultStoreDir returns the default job store directory:
// $XDG_DATA_HOME/cargoship/restore-jobs or ~/.cargoship/restore-jobs.
//
// #1245: with XDG_DATA_HOME set it used to return $XDG_DATA_HOME/restore-jobs,
// straight in the shared data directory, unlike every other CargoShip store.
// NewDefaultStore moves jobs saved there.
func DefaultStoreDir() (string, error) {
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "cargoship", "restore-jobs"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home dir: %w", err)
	}
	return filepath.Join(home, ".cargoship", "restore-jobs"), nil
}

// legacyXDGStoreDir is where releases before #1245 kept restore jobs when
// XDG_DATA_HOME was set, or "" when it isn't.
func legacyXDGStoreDir() string {
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "restore-jobs")
	}
	return ""
}

// NewStore creates a Store rooted at dir, creating the directory if needed.
func NewStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create job store dir %q: %w", dir, err)
	}
	return &Store{dir: dir}, nil
}

// NewDefaultStore creates a Store at the default directory. Jobs a release
// before #1245 saved in $XDG_DATA_HOME/restore-jobs are moved into it first,
// so a pending Glacier restore isn't stranded by the upgrade.
func NewDefaultStore() (*Store, error) {
	dir, err := DefaultStoreDir()
	if err != nil {
		return nil, err
	}
	s, err := NewStore(dir)
	if err != nil {
		return nil, err
	}
	if legacy := legacyXDGStoreDir(); legacy != "" {
		if err := s.adoptLegacyJobs(legacy); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// adoptLegacyJobs moves the restore jobs in legacy into s, once. legacy is in
// the shared XDG data directory, so a file is moved only when it is a restore
// job: JSON whose id is its file name and whose s3_url is an S3 URL. Anything
// else is left where it is, and so is a job s already has under the same ID
// (the copy in s is the newer one). legacy is removed once it is empty.
func (s *Store) adoptLegacyJobs(legacy string) error {
	if fi, err := os.Lstat(legacy); errors.Is(err, fs.ErrNotExist) || (err == nil && !fi.IsDir()) {
		return nil // nothing saved there, or not ours
	}
	entries, err := os.ReadDir(legacy)
	if err != nil {
		return fmt.Errorf("read restore jobs saved in %s: %w", legacy, err)
	}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !e.Type().IsRegular() || !isLegacyJob(filepath.Join(legacy, e.Name()), id) {
			continue
		}
		if _, err := os.Lstat(s.jobPath(id)); err == nil {
			continue
		}
		if err := os.Rename(filepath.Join(legacy, e.Name()), s.jobPath(id)); err != nil {
			return fmt.Errorf("move restore job %s from %s to %s: %w", id, legacy, s.dir, err)
		}
	}
	_ = os.Remove(legacy) // only succeeds when nothing else is left in it
	return nil
}

// isLegacyJob reports whether the file at p is a restore job saved under id.
func isLegacyJob(p, id string) bool {
	data, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	var job Job
	if json.Unmarshal(data, &job) != nil {
		return false
	}
	return job.ID == id && strings.HasPrefix(job.S3URL, "s3://")
}

// Save writes a job to disk, creating or overwriting the job file.
//
// #3006: it writes a temp file beside the job file, syncs it, renames it
// over the job file, and syncs the directory (internal/fsync). It wrote the
// job file in place, so a crash or a power loss during a save could leave
// it torn. A save now leaves the job file as it was, or as saved.
func (s *Store) Save(job *Job) error {
	job.Floor = floor.Mark // #3166
	data, err := json.MarshalIndent(job, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal job %s: %w", job.ID, err)
	}
	// Not a .json name, so List takes no temp file a crash left for a job.
	f, err := os.CreateTemp(s.dir, "."+job.ID+".*.tmp")
	if err != nil {
		return fmt.Errorf("write job %s: %w", job.ID, err)
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	if serr := s.fsync.SyncFile(f); werr == nil {
		werr = serr
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write job %s: %w", job.ID, werr)
	}
	// #3006 review, item 1: on Windows the rename is refused while another
	// handle holds the job file, as a reader's os.Open does, so it waits that
	// out, as the budget store does (#1031).
	if err := retryTransient(func() error { return os.Rename(tmp, s.jobPath(job.ID)) }); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write job %s: %w", job.ID, err)
	}
	// Best-effort once the job is in place (#2960 review round 2): the store
	// has no channel for a warning, and the job is saved.
	_ = s.fsync.SyncDir(s.dir)
	return nil
}

// Load reads a single job by ID. A job file that can't be read is an
// *UnreadableJobsError (#3006).
func (s *Store) Load(id string) (*Job, error) {
	job, err := s.read(id)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("no restore job with ID %q", id)
	case err != nil:
		return nil, &UnreadableJobsError{Files: []UnreadableJob{s.unreadable(id, err)}}
	}
	return job, nil
}

// read reads and parses the job file of id. Bytes that aren't a job's JSON
// are a *notAJobError, and a job a release before v0.58.0 saved is refused
// (floor.ErrBelow, the format floor, #3166). The read waits out a transient
// sharing error, as a save's rename on Windows makes for a moment.
func (s *Store) read(id string) (*Job, error) {
	var data []byte
	err := retryTransient(func() error {
		var rerr error
		data, rerr = os.ReadFile(s.jobPath(id))
		return rerr
	})
	if err != nil {
		return nil, err
	}
	var job Job
	what := fmt.Sprintf("restore job %s at %s", id, s.jobPath(id))
	if err := json.Unmarshal(data, &job); err != nil {
		if ferr := floor.CheckJSON(what, data); ferr != nil {
			return nil, jobFloorRefusal(ferr)
		}
		return nil, &notAJobError{err: err}
	}
	if err := floor.Check(what, job.Floor); err != nil {
		return nil, jobFloorRefusal(err)
	}
	return &job, nil
}

// jobWayOn is the way on from a restore job a release before v0.58.0 saved
// (#3166 review round 6): that release's restore continues it, and its
// `restore jobs` checks it, or the file goes. floor.ErrBelow's text, the
// fact alone, gives none.
const jobWayOn = "finish its restore with that release's signed binary (still downloadable), or remove the file"

// jobFloorRefusal is err, the format floor's refusal of a job file, with the
// way on from one a release before v0.58.0 saved (jobWayOn). One a later
// release saved says to upgrade, as err does.
func jobFloorRefusal(err error) error {
	if errors.Is(err, floor.ErrBelow) {
		return floor.WithWay(err, jobWayOn)
	}
	return err
}

// List returns all jobs, sorted by creation time (oldest first). When a job
// file can't be read, it returns the jobs it reads with an
// *UnreadableJobsError that names each file it can't (#3006).
func (s *Store) List() ([]*Job, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read job store: %w", err)
	}
	var jobs []*Job
	var unreadable []UnreadableJob
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if e.IsDir() || !ok {
			continue
		}
		job, err := s.read(id)
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted since the directory was read
		}
		if err != nil {
			// #3006: this skipped the file without a word.
			unreadable = append(unreadable, s.unreadable(id, err))
			continue
		}
		jobs = append(jobs, job)
	}
	sort.Slice(jobs, func(i, j int) bool {
		return jobs[i].CreatedAt.Before(jobs[j].CreatedAt)
	})
	if len(unreadable) > 0 {
		return jobs, &UnreadableJobsError{Files: unreadable}
	}
	return jobs, nil
}

// Delete removes a job file from disk.
func (s *Store) Delete(id string) error {
	err := retryTransient(func() error { return os.Remove(s.jobPath(id)) })
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete job %s: %w", id, err)
	}
	return nil
}

// CleanCompleted removes all jobs with status Complete or Failed older than age.
// A job file that can't be read is left as it is, and named by the
// *UnreadableJobsError it returns with the count of the jobs it removed
// (#3006): it may be a pending job's.
func (s *Store) CleanCompleted(age time.Duration) (int, error) {
	jobs, err := s.List()
	var unreadable *UnreadableJobsError
	if err != nil && !errors.As(err, &unreadable) {
		return 0, err
	}
	cutoff := time.Now().Add(-age)
	removed := 0
	for _, j := range jobs {
		if (j.Status == JobStatusComplete || j.Status == JobStatusFailed) &&
			j.CreatedAt.Before(cutoff) {
			if err := s.Delete(j.ID); err == nil {
				removed++
			}
		}
	}
	if unreadable != nil {
		return removed, unreadable
	}
	return removed, nil
}

// jobPath returns the file path for job with the given ID.
func (s *Store) jobPath(id string) string {
	return filepath.Join(s.dir, id+".json")
}

// NewJob creates a new Job with a random ID and the current time, saving it to
// the store. Each fill sets more of the job's fields before that one save.
//
// #3006: restore saved a job with NewJob, then filled in the upload it
// resolved and its policies, and saved it again, so a second save that
// failed left a job listed that would download another version, under none
// of those policies. A NewJob whose save fails leaves no job.
func (s *Store) NewJob(
	s3URL, outputDir, region, tier string,
	restoreDays int32,
	bucket string,
	chunkKeys []string,
	selection SelectionCriteria,
	estimatedCostUSD float64,
	fill ...func(*Job),
) (*Job, error) {
	id, err := generateID()
	if err != nil {
		return nil, fmt.Errorf("generate job ID: %w", err)
	}
	// #917: a relative output directory was later resolved against whatever
	// directory `restore jobs download` ran in, writing (and overwriting) files
	// in the wrong project.
	if outputDir, err = filepath.Abs(outputDir); err != nil {
		return nil, fmt.Errorf("resolve output directory: %w", err)
	}
	job := &Job{
		ID:               id,
		Status:           JobStatusPendingGlacier,
		S3URL:            s3URL,
		OutputDir:        outputDir,
		Region:           region,
		Tier:             tier,
		RestoreDays:      restoreDays,
		Bucket:           bucket,
		ChunkKeys:        chunkKeys,
		Selection:        selection,
		EstimatedCostUSD: estimatedCostUSD,
		CreatedAt:        time.Now(),
	}
	for _, f := range fill {
		f(job)
	}
	if err := s.Save(job); err != nil {
		return nil, err
	}
	return job, nil
}

// generateID returns a random 8-byte hex string.
func generateID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
