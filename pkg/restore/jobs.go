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
	"github.com/scttfrdmn/cargoship/internal/jsonkeys"
	"github.com/scttfrdmn/cargoship/internal/keep"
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
	// OutputDir is the local destination directory, absolute since #917.
	// #3170: a job that records a relative one, as a release before v0.43.0
	// saved it, is refused (Load, List), as where it meant is unknown.
	OutputDir string `json:"output_dir"`
	// Prefix and UploadID are the resolved location of the upload to restore
	// (#917), so a --dataset-id restore downloads the version it selected.
	// #3170: every job records UploadID, and one that doesn't is refused; a
	// job saved before #917 recorded neither, and its S3 URL was parsed.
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
		if floor.WayOn(f.Err) != "" {
			descs[i] = name(refusals[i]) // #3166, #3170: it names the job and its file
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

// describe says why f can't be read and what to do, with its ID, its path
// and its error as name returns them. Only a torn file is blamed on a torn
// write, with advice to remove it once its restore is saved again (#3006
// review, item 2). Every file was, so one the user may not read, as `sudo
// cargoship restore` saves it, was to be removed, a valid pending job with
// it, and its retrieval paid for again.
func (f UnreadableJob) describe(name func(string) string) string {
	why := name(fmt.Sprint(f.Err))
	if floor.Refused(f.Err) || errors.Is(f.Err, ErrIncompleteJob) {
		return why // #3166, #3170: it names the job and its file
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

// Unwrap returns the decode's error, and keep.ErrDamaged (#3170 review,
// round 4, rule A).
func (e *notAJobError) Unwrap() []error { return []error{e.err, keep.ErrDamaged} }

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
// NewDefaultStore moved the jobs saved there into this directory until
// #3170. It no longer does, and no command reads a job there; the `restore
// jobs` commands warn of each (StrandedJobsWarning).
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

// legacyXDGStoreDir is where releases before v0.47.0 (#1245) kept restore
// jobs when XDG_DATA_HOME was set, or "" when it isn't.
func legacyXDGStoreDir() string {
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "restore-jobs")
	}
	return ""
}

// StrandedJobsWarning is the warning of the restore jobs a release before
// v0.47.0 saved in $XDG_DATA_HOME/restore-jobs (#1245), with each name, and
// each error, as name shows it; "" when there is none. A release from v0.47.0
// to v0.57.0 moved each into the job store (DefaultStoreDir). #3170: this one
// doesn't, and reads none there, but it still looks, so that such a job,
// whose Glacier retrieval may have been requested, and billed, isn't passed
// over without a word. The directory is shared, so a file there is taken
// for a job only as the move took it: <id>.json, a regular file that holds
// JSON whose id is <id> and whose s3_url is an S3 URL. Each is named with the
// format floor's refusal of it, and the way on from it, each way on once
// (floor.List). Nothing there is moved, removed or written.
func StrandedJobsWarning(name func(string) string) string {
	legacy := legacyXDGStoreDir()
	if fi, err := os.Lstat(legacy); legacy == "" || err != nil || !fi.IsDir() {
		return "" // nothing saved there, or not ours
	}
	entries, err := os.ReadDir(legacy)
	if err != nil {
		return name(fmt.Sprintf("can't look in %s for restore jobs a release before v0.47.0 saved there, outside "+
			"the job store, which this release doesn't read: %v", legacy, err))
	}
	var refusals []error
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		p := filepath.Join(legacy, e.Name())
		if !ok || !e.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(p) // #nosec G304 -- a file in the legacy job directory, read, never written
		if err != nil || !isLegacyJob(data, id) {
			continue
		}
		refusals = append(refusals, strandedJobRefusal(id, p, data))
	}
	if len(refusals) == 0 {
		return ""
	}
	named, after := floor.List(refusals, len(refusals))
	for i := range named {
		named[i] = name(named[i])
	}
	for _, w := range after {
		named = append(named, strings.ToUpper(w[:1])+w[1:])
	}
	store, err := DefaultStoreDir()
	if err != nil {
		store = "the job store"
	}
	return fmt.Sprintf("%s holds %d restore %s saved outside the job store, %s, which no command of this release "+
		"reads there. %s", name(legacy), len(refusals), plural(len(refusals), "job", "jobs"), name(store),
		strings.Join(named, ". "))
}

// strandedJobRefusal is the format floor's refusal of data, the job id saved
// at path outside the job store (StrandedJobsWarning), with the way on. Every
// job there is a release's before v0.58.0 (jobWayOn). One a later release
// marks says to upgrade. One at this release's floor was moved there by hand,
// and the way on is to move it back.
func strandedJobRefusal(id, path string, data []byte) error {
	what := fmt.Sprintf("restore job %s at %s", id, path)
	if err := floor.CheckJSON(what, data); err != nil {
		return jobFloorRefusal(err)
	}
	return floor.WithWay(errors.New(what+" is outside the job store"), "move it into the job store")
}

// isLegacyJob reports whether data, a file named for id, is a restore job's:
// JSON whose id is id and whose s3_url is an S3 URL.
func isLegacyJob(data []byte, id string) bool {
	var job struct {
		ID    string `json:"id"`
		S3URL string `json:"s3_url"`
	}
	if json.Unmarshal(data, &job) != nil {
		return false
	}
	return job.ID == id && strings.HasPrefix(job.S3URL, "s3://")
}

// plural is one when n is 1, and many otherwise.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// NewStore creates a Store rooted at dir, creating the directory if needed.
func NewStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create job store dir %q: %w", dir, err)
	}
	return &Store{dir: dir}, nil
}

// NewDefaultStore creates a Store at the default directory.
func NewDefaultStore() (*Store, error) {
	dir, err := DefaultStoreDir()
	if err != nil {
		return nil, err
	}
	return NewStore(dir)
}

// Save writes a job to disk, creating or overwriting the job file.
//
// #3006: it writes a temp file beside the job file, syncs it, renames it
// over the job file, and syncs the directory (internal/fsync). It wrote the
// job file in place, so a crash or a power loss during a save could leave
// it torn. A save now leaves the job file as it was, or as saved.
//
// #3170 review, round 3: it reads the job file first, and keeps one a read
// refuses as it is (keep.MustKeep), which is the error.
func (s *Store) Save(job *Job) error {
	job.Floor = floor.Mark // #3166
	data, err := json.MarshalIndent(job, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal job %s: %w", job.ID, err)
	}
	return s.record(job.ID).Replace(func() error { return s.writeJob(job.ID, data) })
}

// record is the keep.Record of job id's file (#3170 review, round 3): read
// as Load reads it. The way on from one kept is the one its refusal gives,
// or else to remove the file, as `restore jobs clean` doesn't.
func (s *Store) record(id string) keep.Record {
	return keep.Record{Name: keep.RestoreJob, What: "restore job " + id, Path: s.jobPath(id),
		Read: func() error {
			_, err := s.read(id)
			return err
		},
		WayOn: func(err error) string {
			if floor.WayOn(err) != "" {
				return ""
			}
			return "remove the file, once its restore is finished or no longer wanted"
		}}
}

// writeJob writes data, job id's encoding, as its file: through a temp file
// and a rename, synced (#3006). Save calls it through its keep.Record.
func (s *Store) writeJob(id string, data []byte) error {
	// Not a .json name, so List takes no temp file a crash left for a job.
	f, err := os.CreateTemp(s.dir, "."+id+".*.tmp")
	if err != nil {
		return fmt.Errorf("write job %s: %w", id, err)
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
		return fmt.Errorf("write job %s: %w", id, werr)
	}
	// #3006 review, item 1: on Windows the rename is refused while another
	// handle holds the job file, as a reader's os.Open does, so it waits that
	// out, as the budget store does (#1031).
	if err := retryTransient(func() error { return os.Rename(tmp, s.jobPath(id)) }); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write job %s: %w", id, err)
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
// are a *notAJobError, a job a release before v0.58.0 saved is refused
// (floor.ErrBelow, the format floor, #3166), and so is one that lacks what
// every job NewJob saves records (ErrIncompleteJob, #3170). The read waits
// out a transient sharing error, as a save's rename on Windows makes for a
// moment.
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
	// #3170 review, round 4, rule A: the floor's check before the decode,
	// so a job a later release saved is refused as that even where its body
	// doesn't decode; what it lets through is this release's, and a body
	// that doesn't decode is damage.
	what := fmt.Sprintf("restore job %s at %s", id, s.jobPath(id))
	if ferr := floor.CheckJSON(what, data); ferr != nil {
		return nil, jobFloorRefusal(ferr)
	}
	var job Job
	if err := json.Unmarshal(data, &job); err != nil {
		return nil, &notAJobError{err: err}
	}
	if err := floor.Check(what, job.Floor); err != nil {
		return nil, jobFloorRefusal(err)
	}
	missing, err := jsonkeys.Missing(data, &job)
	if err != nil {
		return nil, &notAJobError{err: err}
	}
	if err := refuseIncompleteJob(id, s.jobPath(id), &job, missing); err != nil {
		return nil, err
	}
	return &job, nil
}

// incompleteJob says what job records that every job NewJob saves doesn't
// (#3170): no upload_id, or a relative output_dir; "" for neither.
func incompleteJob(job *Job) string {
	switch {
	case job.UploadID == "":
		return "records no upload_id"
	case !filepath.IsAbs(job.OutputDir):
		return fmt.Sprintf("records the output_dir %q, which isn't absolute", job.OutputDir)
	}
	return ""
}

// JobSchema is the schema version of the keys every restore job this
// release saves records (jsonkeys.Required of Job), which
// testdata/required/job.golden pins (#3170 review, finding 2). Load and List
// refuse a job without one of them, and the way on, running the restore
// again, bills another retrieval, so a change to them steps it, with a
// decision, made then, about the jobs saved at the old one; a field that
// may be missing is optional, with its default stated where it is read.
// See the jsonkeys package doc.
const JobSchema = 1

// ErrIncompleteJob is the error, wrapped, of a restore job Load and List
// refuse for a field missing or out of range that every job NewJob saves
// records (#3170).
var ErrIncompleteJob = errors.New("a field every restore job records is missing or out of range")

// incompleteJobError is a refusal that wraps ErrIncompleteJob.
type incompleteJobError struct{ text string }

func (e *incompleteJobError) Error() string { return e.text }

// Is reports whether target is ErrIncompleteJob, or keep.ErrOlder: a job the
// format floor let through, so this release's, that lacks a field is its
// own older form (#3170 review, round 4, rule A).
func (e *incompleteJobError) Is(target error) bool {
	return target == ErrIncompleteJob || target == keep.ErrOlder
}

// refuseIncompleteJob returns the refusal of job, read from the job file
// path of id, that lacks missing, the keys every job records
// (jsonkeys.Missing), or records no upload_id or a relative output_dir
// (#3170); nil when it records them all. restore saves every job with
// NewJob, which makes the directory absolute, and records the upload it
// resolved, and encoding/json writes each field whose tag has no omitempty.
// Decoded, a missing key read as zero: a job without chunk_keys had no
// object for `restore jobs check` to look at, which found it ready. A job
// saved before #917
// recorded no upload, and its download parsed the S3 URL; one saved before
// v0.43.0 could record a relative directory, which its download refused
// unless given --output. The format floor refuses such a job now, so one
// that lacks them is damaged: it is refused with the file and the field
// named, and the way on, once. Nothing is removed or written.
func refuseIncompleteJob(id, path string, job *Job, missing []string) error {
	why := incompleteJob(job)
	if len(missing) > 0 {
		why = "records no " + jsonkeys.List(missing)
	}
	if why == "" {
		return nil
	}
	restoreOf := "its restore"
	if job.S3URL != "" {
		restoreOf = "its restore of " + job.S3URL
	}
	return floor.WithWay(&incompleteJobError{text: fmt.Sprintf("restore job %s can't be used: its file, %s, %s", id,
		path, why)}, fmt.Sprintf("run %s again, which saves a new job and requests the retrieval only of the objects "+
		"S3 has neither restored nor under way, then remove %s", restoreOf, path))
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

// Delete removes a job file from disk. #3170 review, round 3: it reads
// the job first, and keeps one a read refuses as it is (keep.MustKeep),
// which is the error.
func (s *Store) Delete(id string) error {
	err := s.record(id).Remove(func(path string) error {
		return retryTransient(func() error { return os.Remove(path) })
	})
	if err != nil && !errors.Is(err, keep.ErrKept) {
		return fmt.Errorf("delete job %s: %w", id, err)
	}
	return err
}

// CleanCompleted removes all jobs with status Complete or Failed older than age.
// A job file that can't be read is left as it is, and named by the
// *UnreadableJobsError it returns with the count of the jobs it removed
// (#3006): it may be a pending job's. #3170 review, round 3: a finished job
// its Delete didn't remove, as one whose file a read now refuses, which is
// kept as it is, is named by the *NotRemovedJobsError it returns, with why;
// errors.As finds each.
func (s *Store) CleanCompleted(age time.Duration) (int, error) {
	jobs, err := s.List()
	var unreadable *UnreadableJobsError
	if err != nil && !errors.As(err, &unreadable) {
		return 0, err
	}
	cutoff := time.Now().Add(-age)
	removed := 0
	var failed []error
	for _, j := range jobs {
		if (j.Status == JobStatusComplete || j.Status == JobStatusFailed) &&
			j.CreatedAt.Before(cutoff) {
			if err := s.Delete(j.ID); err != nil {
				failed = append(failed, err)
				continue
			}
			removed++
		}
	}
	var errs []error
	if len(failed) > 0 {
		errs = append(errs, &NotRemovedJobsError{Errs: failed})
	}
	if unreadable != nil {
		errs = append(errs, unreadable)
	}
	return removed, errors.Join(errs...)
}

// NotRemovedJobsError is CleanCompleted's error for the finished jobs it
// was to remove and didn't (#3170 review, round 3): each one's Delete
// error, in the order it listed them. A job file kept as it is says so,
// and its way on is stated once (floor.List).
type NotRemovedJobsError struct {
	// Errs are the Delete errors, one to a job.
	Errs []error
}

// Error names each job and why it wasn't removed.
func (e *NotRemovedJobsError) Error() string {
	named, after := floor.List(e.Errs, len(e.Errs))
	if len(named) == 1 && len(after) == 0 {
		return named[0]
	}
	return fmt.Sprintf("%d finished restore jobs weren't removed: %s", len(e.Errs), strings.Join(append(named, after...), "; "))
}

// Unwrap returns each Delete error, so errors.Is finds keep.ErrKept in e.
func (e *NotRemovedJobsError) Unwrap() []error { return e.Errs }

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
// of those policies. A NewJob whose save fails leaves no job. #3170: nor
// does one whose fill records no upload (UploadID): Load refuses such a job.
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
	// #3170: nor one Load would refuse. restore's fill records the upload
	// it resolved.
	if why := incompleteJob(job); why != "" {
		return nil, fmt.Errorf("restore job %s isn't saved: it %s", id, why)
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
