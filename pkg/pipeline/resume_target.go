package pipeline

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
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
		e.UploadID, e.Stored, plural(e.Stored, "file", "files"), e.Root, e.Root, e.UploadID, e.Upload)
}

// refuseNoStoredFiles returns the NoStoredFilesError of a resume whose source
// holds, as a regular file, none of the files its upload stored, and nil
// otherwise, and for a run that resumes nothing or found nothing stored.
func (p *Pipeline) refuseNoStoredFiles() error {
	paths := p.resumeIdx.storedPaths()
	if len(paths) == 0 {
		return nil
	}
	for _, path := range paths {
		if fi, err := os.Lstat(filepath.FromSlash(path)); err == nil && fi.Mode().IsRegular() {
			return nil
		}
	}
	upload := "s3://" + p.config.S3Bucket + "/" + manifest.UploadsPrefix(p.config.S3Prefix) + p.config.UploadID
	return &NoStoredFilesError{UploadID: p.config.UploadID, Root: p.resumeSource, Upload: upload, Stored: len(paths)}
}

// refuseOtherTarget is the resume check NewPipeline makes on the partial
// manifest it loaded (#1435), and of the prefix it records (#2132).
func refuseOtherTarget(m *manifest.Manifest, cfg *PipelineConfig) error {
	if err := ResumeTargetMismatch(m, cfg.SourcePath, cfg.S3Bucket, cfg.S3Prefix); err != nil {
		return fmt.Errorf("refusing to resume: %w; resuming it would add this run's files to it. "+
			"Resume it with the source and destination it was started with, or start a new upload", err)
	}
	return RefuseStrayPrefix(m, cfg.S3Bucket, "its partial manifest")
}
