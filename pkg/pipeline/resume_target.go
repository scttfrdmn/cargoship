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

// refuseOtherTarget is the resume check NewPipeline makes on the partial
// manifest it loaded (#1435).
func refuseOtherTarget(m *manifest.Manifest, cfg *PipelineConfig) error {
	if err := ResumeTargetMismatch(m, cfg.SourcePath, cfg.S3Bucket, cfg.S3Prefix); err != nil {
		return fmt.Errorf("refusing to resume: %w; resuming it would add this run's files to it. "+
			"Resume it with the source and destination it was started with, or start a new upload", err)
	}
	return nil
}
