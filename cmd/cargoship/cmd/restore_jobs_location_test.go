package cmd

import (
	"path/filepath"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// TestJobOutputDir pins #917: the download never resolves a relative directory
// against the current one. #3170: a job's own is absolute (the store refuses
// one that isn't), and --output is made so.
func TestJobOutputDir(t *testing.T) {
	abs := filepath.Join(t.TempDir(), "out")
	if got, err := jobOutputDir(&restore.Job{ID: "j", OutputDir: abs}, ""); err != nil || got != abs {
		t.Errorf("saved absolute dir: got %q, %v", got, err)
	}
	got, err := jobOutputDir(&restore.Job{ID: "j", OutputDir: abs}, "here")
	if err != nil || !filepath.IsAbs(got) || filepath.Base(got) != "here" {
		t.Errorf("--output must be made absolute: %q, %v", got, err)
	}
}

// TestJobUploadLocation pins #917: a job's download reads the upload its
// restore resolved (a --dataset-id restore's version), in the bucket its
// S3 URL names. #3170: every job records it; a job saved before #917
// recorded none, and its S3 URL was parsed (#1238).
func TestJobUploadLocation(t *testing.T) {
	b, p, u, err := jobUploadLocation(&restore.Job{S3URL: "s3://bkt/team/data", Bucket: "bkt", Prefix: "team/data", UploadID: "v3"})
	if err != nil || b != "bkt" || p != "team/data" || u != "v3" {
		t.Errorf("resolved: %q %q %q %v", b, p, u, err)
	}
	b, p, u, err = jobUploadLocation(&restore.Job{S3URL: "s3://bkt/uploads/abc", UploadID: "abc"})
	if err != nil || b != "bkt" || p != "" || u != "abc" {
		t.Errorf("a bucket root: %q %q %q %v", b, p, u, err)
	}
	if _, _, _, err := jobUploadLocation(&restore.Job{S3URL: "not-a-url", UploadID: "abc"}); err == nil {
		t.Errorf("a URL that isn't an S3 URL must fail")
	}
}
