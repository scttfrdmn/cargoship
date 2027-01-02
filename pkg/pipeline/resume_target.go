package pipeline

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// ResumeTargetMismatch returns an error naming what differs when the partial
// manifest m records an upload of another source directory, or to another
// bucket or prefix, than sourcePath to bucket/prefix, and nil when they agree
// (#1435). A resume adds the files it scans to the upload m records, so
// resuming another source's upload finished that upload with this source's
// files in it, and the files of the first source it had not stored yet missing.
//
// A field the partial manifest leaves empty (written by a caller that set no
// source path) can't be compared and is not a mismatch; neither is an empty
// sourcePath.
func ResumeTargetMismatch(m *manifest.Manifest, sourcePath, bucket, prefix string) error {
	var diffs []string
	if m.SourcePath != "" && sourcePath != "" && !sameSourcePath(m.SourcePath, sourcePath) {
		diffs = append(diffs, fmt.Sprintf("source %s (this run: %s)", m.SourcePath, filepath.ToSlash(sourcePath)))
	}
	if m.Bucket != "" && m.Bucket != bucket {
		diffs = append(diffs, fmt.Sprintf("bucket %s (this run: %s)", m.Bucket, bucket))
	}
	if manifest.NormalizePrefix(m.Prefix) != manifest.NormalizePrefix(prefix) {
		diffs = append(diffs, fmt.Sprintf("prefix %q (this run: %q)", manifest.NormalizePrefix(m.Prefix), manifest.NormalizePrefix(prefix)))
	}
	if len(diffs) == 0 {
		return nil
	}
	return fmt.Errorf("upload %s is an upload of %s", m.UploadID, strings.Join(diffs, ", "))
}

// sameSourcePath reports whether recorded, a manifest's source_path, names the
// directory path does: the same path once cleaned (in either separator form),
// or the same directory on disk, which also covers a path that differs in case
// on a case-insensitive file system.
func sameSourcePath(recorded, path string) bool {
	a := filepath.ToSlash(filepath.Clean(filepath.FromSlash(recorded)))
	b := filepath.ToSlash(filepath.Clean(path))
	if a == b || (runtime.GOOS == "windows" && strings.EqualFold(a, b)) {
		return true
	}
	ra, errA := os.Stat(filepath.FromSlash(recorded))
	rb, errB := os.Stat(path)
	return errA == nil && errB == nil && os.SameFile(ra, rb)
}

// resumeRoot is the root a resume scans (#1959 review round 1, F2): root, or
// recorded, the source root the upload records, when root names that
// directory by another spelling (sameSourcePath: a case variant on a file
// system that compares names without case, or a link to it). The scan's paths
// are what the entries the resume keeps are matched by, so a scan of another
// spelling found none of the stored files: the resume left each of them out
// of the manifest, deleted the objects that held them, and stored them again
// under paths outside the root the manifest records, which a restore then
// wrote out by their whole path.
func resumeRoot(recorded, root string) string {
	if recorded == "" {
		return root
	}
	r := filepath.FromSlash(recorded)
	if filepath.Clean(root) == filepath.Clean(r) {
		return root
	}
	return r
}

// NoStoredFilesError refuses a resume whose source holds none of the files
// its upload stored (#1959 review round 1): a volume that isn't mounted, or
// another directory. The resume would leave each of them out of the manifest
// and delete the objects that hold them.
type NoStoredFilesError struct {
	UploadID string
	Root     string // the source root the upload records
	Upload   string // the upload's s3:// URL
	Stored   int    // how many files the upload stored
}

// Error says what the source lacks, and the two ways on.
func (e *NoStoredFilesError) Error() string {
	return fmt.Sprintf("refusing to resume upload %s: it stored %d %s from %s, and none of them is there now. Check "+
		"that the volume is mounted and that %s is the directory the upload is of, then run the same command again; "+
		"nothing was stored or deleted, and the resume state is kept. If the source really no longer has those "+
		"files, remove the upload's resume state with "+
		"`cargoship resume clean %s`, delete what it stored with `cargoship delete %s`, and start a fresh upload",
		e.UploadID, e.Stored, plural(e.Stored, "file", "files"), e.Root, e.Root, shellarg.Quote(e.UploadID),
		shellarg.Quote(e.Upload))
}

// StoredFilesGoneError refuses a resume whose source lacks more of the files
// its upload stored than the cap allows (#2204): a share with a sub-mount
// gone, say. The #1959 guard (NoStoredFilesError) refused only a source with
// none of them, so with one file there the resume left every other one out of
// its manifest and deleted the objects that held them, where an uninterrupted
// run would have stored them all. The cap is sync's: the --max-delete-percent
// the sync ran with, or a ghostship watch path's max_delete_percent, or an
// upload --incremental's --max-delete-percent (#2483), which the resume state
// saves, and otherwise manifest.DefaultMaxDeletePercent. A resume takes no
// guard flags, and 100 turns the cap off, as it does sync's.
type StoredFilesGoneError struct {
	UploadID string
	Root     string   // the source root the upload records
	Upload   string   // the upload's s3:// URL
	Stored   int      // how many files the upload stored
	Gone     []string // the paths of those of them that aren't there now, sorted
	// MaxPercent is the cap, and Saved says where it came from: "" for the
	// default, or resume.CycleSync, resume.CycleGhostship or SavedByUpload
	// for the one the upload's state saved.
	MaxPercent int
	Saved      string
}

// SavedByUpload is StoredFilesGoneError.Saved for a cap that `upload
// --incremental --max-delete-percent` set (#2483 review round 2): its state
// saves the cap and no cycle.
const SavedByUpload = "upload"

// goneNamed is how many of the files it lacks a StoredFilesGoneError names.
const goneNamed = 5

// Error says how many of the stored files are gone, names the first of them
// relative to the root, and gives the cap and the ways on.
func (e *StoredFilesGoneError) Error() string {
	base := strings.TrimSuffix(e.Root, "/") + "/"
	named := make([]string, 0, goneNamed)
	for _, p := range e.Gone[:min(len(e.Gone), goneNamed)] {
		named = append(named, strings.TrimPrefix(p, base))
	}
	more := ""
	if n := len(e.Gone) - len(named); n > 0 {
		more = fmt.Sprintf(" and %d more", n)
	}
	limit := fmt.Sprintf("the default %d%% cap", e.MaxPercent)
	switch e.Saved {
	case resume.CycleSync:
		limit = fmt.Sprintf("the %d%% cap the sync ran with (--max-delete-percent)", e.MaxPercent)
	case resume.CycleGhostship:
		limit = fmt.Sprintf("the %d%% cap of the watch path (max_delete_percent)", e.MaxPercent)
	case SavedByUpload:
		limit = fmt.Sprintf("the %d%% cap the upload ran with (upload --incremental --max-delete-percent)", e.MaxPercent)
	}
	return fmt.Sprintf("refusing to resume upload %s: %d of the %d files it stored from %s are not there now, over "+
		"%s: %s%s. The resume would leave them out of the upload and delete the objects that hold them. A source "+
		"that is partly missing, such as a share with a sub-mount gone, looks like this. Check that %s is whole, "+
		"then run the same command again; nothing was stored or deleted, and the resume state is kept. If those "+
		"files really are gone, remove the upload's resume state with `cargoship resume clean %s`, delete what it "+
		"stored with `cargoship delete %s`, and start a fresh upload",
		e.UploadID, len(e.Gone), e.Stored, e.Root, limit, strings.Join(named, ", "), more, e.Root,
		shellarg.Quote(e.UploadID), shellarg.Quote(e.Upload))
}

// refuseNoStoredFiles returns the NoStoredFilesError of a resume whose source
// holds, as a regular file, none of the files its upload stored, and the
// StoredFilesGoneError of one whose source lacks more of them than the cap
// allows (#2204). It returns nil otherwise, and for a run that resumes
// nothing or found nothing stored.
func (p *Pipeline) refuseNoStoredFiles() error {
	paths := p.resumeIdx.storedPaths()
	if len(paths) == 0 {
		return nil
	}
	var gone []string
	for _, path := range paths {
		if fi, err := os.Lstat(filepath.FromSlash(path)); err != nil || !fi.Mode().IsRegular() {
			gone = append(gone, path)
		}
	}
	upload := "s3://" + p.config.S3Bucket + "/" + manifest.UploadsPrefix(p.config.S3Prefix) + p.config.UploadID
	if len(gone) == len(paths) {
		return &NoStoredFilesError{UploadID: p.config.UploadID, Root: p.resumeSource, Upload: upload, Stored: len(paths)}
	}
	guard := manifest.DeletionGuard{MaxDeletePercent: p.config.MaxDeletePercent}
	if guard.WithinCap(len(paths)-len(gone), len(paths)) {
		return nil
	}
	refused := &StoredFilesGoneError{UploadID: p.config.UploadID, Root: p.resumeSource, Upload: upload,
		Stored: len(paths), Gone: gone, MaxPercent: manifest.DefaultMaxDeletePercent}
	if pct := p.config.MaxDeletePercent; pct > 0 {
		refused.MaxPercent, refused.Saved = pct, p.config.SyncCycle
		if refused.Saved == "" {
			// #2483 review round 2: a cap with no cycle is an upload
			// --incremental's. A sync's state has saved its cycle since
			// before it saved a cap (#1625, #1959), so it took every cap
			// for a sync's, and named "the cap the sync ran with".
			refused.Saved = SavedByUpload
		}
	}
	return refused
}

// refuseOtherTarget is the resume check NewPipeline makes on the partial
// manifest it loaded (#1435), and of the prefix it records (#2132, #3167).
func refuseOtherTarget(m *manifest.Manifest, cfg *PipelineConfig) error {
	if err := ResumeTargetMismatch(m, cfg.SourcePath, cfg.S3Bucket, cfg.S3Prefix); err != nil {
		return fmt.Errorf("refusing to resume: %w; resuming it would add this run's files to it. "+
			"Resume it with the source and destination it was started with, or start a new upload", err)
	}
	return RefuseNonCanonicalPrefix(m, cfg.S3Bucket, "its partial manifest")
}

// NonCanonicalPrefixError refuses a resume of an upload whose prefix, as
// recorded, isn't its canonical spelling (manifest.CanonicalPrefix), with no
// slash at either end. No write since v0.58.0 starts an upload under another
// (#3167), so the record is an earlier release's, or was edited or planted.
// A run keys the upload's objects with the prefix as recorded
// (objectKeyFor), and the readers look only under the canonical prefix's
// uploads/, so a resume stored its chunks where no reader finds them, and
// its manifest apart from them (#2132).
type NonCanonicalPrefixError struct {
	UploadID, Bucket string
	// Prefix is the prefix as recorded, and Record what recorded it: "its
	// local resume state" or "its partial manifest".
	Prefix, Record string
	// Source is the directory the upload is of; "" when none is recorded.
	Source string
}

// Error says why the upload isn't resumed and how to start it again.
func (e *NonCanonicalPrefixError) Error() string {
	c, _ := manifest.CanonicalPrefix(e.Prefix)
	dest := "s3://" + e.Bucket
	if c != "" {
		dest += "/" + c
	}
	source := "SOURCE"
	if e.Source != "" {
		source = shellarg.Quote(e.Source)
	}
	return fmt.Sprintf("refusing to resume upload %s: %s records the prefix %q, which isn't canonical: its canonical "+
		"spelling is %q, and no release since v0.58.0 starts an upload under another (#3167). A resume keys the "+
		"upload's objects under the prefix as recorded, where no reader looks for them. Nothing was written, and "+
		"any local resume state of it is kept. Start the upload again with `cargoship upload %s %s`, then remove its "+
		"local resume state with `cargoship resume clean %s`. What the stopped run stored, under s3://%s/%s, stays "+
		"billed until you remove it",
		e.UploadID, e.Record, e.Prefix, c, source, shellarg.Quote(dest), shellarg.Quote(e.UploadID), e.Bucket,
		objectKeyFor(e.Prefix, "uploads/"+e.UploadID+"/"))
}

// RefuseNonCanonicalPrefix returns the NonCanonicalPrefixError of a resume,
// to bucket, of the upload m records, when its prefix isn't its canonical
// spelling, and nil otherwise. record says what m was read from: "its local
// resume state" or "its partial manifest". Every route to a resume checks
// what it resumes from with it before it writes anything, beside
// ResumeTargetMismatch, which compares normalized prefixes and so takes "/x"
// for x.
func RefuseNonCanonicalPrefix(m *manifest.Manifest, bucket, record string) error {
	if c, _ := manifest.CanonicalPrefix(m.Prefix); c == m.Prefix {
		return nil
	}
	return &NonCanonicalPrefixError{UploadID: m.UploadID, Bucket: bucket, Prefix: m.Prefix, Record: record,
		Source: m.SourcePath}
}
