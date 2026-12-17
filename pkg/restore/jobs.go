// Package restore provides restore job persistence for tracking long-running
// S3 Glacier/Deep Archive restoration requests across sessions (Issue #202).
package restore

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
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
func (s *Store) Save(job *Job) error {
	data, err := json.MarshalIndent(job, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal job %s: %w", job.ID, err)
	}
	path := s.jobPath(job.ID)
	if err := os.WriteFile(path, data, 0600); err != nil {
		return fmt.Errorf("write job %s: %w", job.ID, err)
	}
	return nil
}

// Load reads a single job by ID.
func (s *Store) Load(id string) (*Job, error) {
	data, err := os.ReadFile(s.jobPath(id))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("no restore job with ID %q", id)
		}
		return nil, fmt.Errorf("read job %s: %w", id, err)
	}
	var job Job
	if err := json.Unmarshal(data, &job); err != nil {
		return nil, fmt.Errorf("parse job %s: %w", id, err)
	}
	return &job, nil
}

// List returns all jobs, sorted by creation time (oldest first).
func (s *Store) List() ([]*Job, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read job store: %w", err)
	}
	var jobs []*Job
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		id := e.Name()[:len(e.Name())-5] // strip .json
		job, err := s.Load(id)
		if err != nil {
			continue // skip corrupt files silently
		}
		jobs = append(jobs, job)
	}
	sort.Slice(jobs, func(i, j int) bool {
		return jobs[i].CreatedAt.Before(jobs[j].CreatedAt)
	})
	return jobs, nil
}

// Delete removes a job file from disk.
func (s *Store) Delete(id string) error {
	err := os.Remove(s.jobPath(id))
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete job %s: %w", id, err)
	}
	return nil
}

// CleanCompleted removes all jobs with status Complete or Failed older than age.
func (s *Store) CleanCompleted(age time.Duration) (int, error) {
	jobs, err := s.List()
	if err != nil {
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
	return removed, nil
}

// jobPath returns the file path for job with the given ID.
func (s *Store) jobPath(id string) string {
	return filepath.Join(s.dir, id+".json")
}

// NewJob creates a new Job with a random ID and the current time, saving it to
// the store. The caller should populate all fields before calling NewJob.
func (s *Store) NewJob(
	s3URL, outputDir, region, tier string,
	restoreDays int32,
	bucket string,
	chunkKeys []string,
	selection SelectionCriteria,
	estimatedCostUSD float64,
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
