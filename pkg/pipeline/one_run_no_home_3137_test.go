package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// runClosed runs p on root, and then closes it, as a command closes its
// pipeline once it is done with the run's upload (#3155 review, round 3): so
// the lock of the upload's runs on this machine is released, and a later run
// of the upload in the test, as a resume, can take it.
func runClosed(ctx context.Context, p *Pipeline, root string) (*Result, error) {
	defer func() { _ = p.Close() }()
	return p.Run(ctx, root)
}

// TestNewPipeline_GoesOnWithNoHomeDirectory pins #3155's review, finding 3:
// with no home directory to find (HOME unset, as for a systemd system
// service, or USERPROFILE on Windows), the lock of the upload's runs (#3137)
// failed with an error lockUpload didn't take for ErrLockUnwritable, so
// NewPipeline refused a fresh run. Before the lock, such a run went ahead,
// and only its state saves warned. It goes ahead now, with the warning that
// it runs without the lock. A resume, which needs the state it can't find,
// is refused.
func TestNewPipeline_GoesOnWithNoHomeDirectory(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("home", "") // plan9
	fresh := PipelineConfig{S3Client: &s3.Client{}, S3Bucket: "b", UseRealS3: true, EnableManifest: true}
	p, err := NewPipeline(&fresh)
	require.NoError(t, err, "a run that resumes nothing goes on without the lock, as it went on without its state")
	assert.NoError(t, p.Close())

	resumed := PipelineConfig{S3Client: &s3.Client{}, S3Bucket: "b", UseRealS3: true, EnableManifest: true,
		ResumeMode: true, ResumeUploadID: "20261230-00000000000000dd"}
	_, err = NewPipeline(&resumed)
	assert.ErrorIs(t, err, resume.ErrLockUnwritable, "a resume can't find the state it continues")
}

// TestDeleteDryRunWay_TellsACompletedUploadFromAnInterruptedOne pins #3155
// review, round 3, item C: the way on said that the delete is refused of an
// upload written to in the last few minutes, and to wait. `cargoship
// delete` deletes a completed upload at once, however recently it was
// written; only an interrupted one is refused then. It says to delete only
// an upload the dry run shows interrupted, never one it shows completed,
// and that a run on another host completing the upload between the dry run
// and the delete is the window #3112 closes.
func TestDeleteDryRunWay_TellsACompletedUploadFromAnInterruptedOne(t *testing.T) {
	way := DeleteDryRunWay("cargoship delete s3://b/p/uploads/u1 --dry-run", "cargoship delete s3://b/p/uploads/u1", "u1")
	assert.NotContains(t, way, "last few minutes", "a completed upload's delete isn't refused by its age")
	for _, want := range []string{
		"`cargoship delete s3://b/p/uploads/u1 --dry-run`",
		"`Will delete upload: u1`", "COMPLETED", "don't delete it",
		"`Will delete interrupted upload: u1`", "`Will delete upload with no manifest: u1`",
		"`cargoship delete s3://b/p/uploads/u1`",
		"another host", "#3112",
	} {
		assert.Contains(t, way, want)
	}
}

// TestNewPipeline_GoesOnWithAStateDirectoryItCantSearch pins #3155 review,
// round 5, item 2: a state directory this user can't search, as one a run
// under sudo made root's, 0700, refused a fresh run, as a lock file there
// that can't be opened, and named that file to remove, which may not be
// there. The directory can't be written, so a fresh run goes on with the
// warning that it runs without the lock, naming the directory and its fix,
// and a resume is refused, as with no home directory. Not on Windows, whose
// directories take their permissions from ACLs a mode doesn't set, nor for
// root, whom a mode doesn't keep out.
func TestNewPipeline_GoesOnWithAStateDirectoryItCantSearch(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a mode keeps a directory from its owner only on Unix, and never from root")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".cargoship", "state")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.Chmod(dir, 0))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	fresh := PipelineConfig{S3Client: &s3.Client{}, S3Bucket: "b", UseRealS3: true, EnableManifest: true}
	var p *Pipeline
	var err error
	warned := captureStderr(t, func() { p, err = NewPipeline(&fresh) })
	require.NoError(t, err, "a fresh run goes on without the lock of a state directory it can't write")
	assert.NoError(t, p.Close())
	assert.Contains(t, warned, "runs without the lock", "and says so")
	assert.Contains(t, warned, dir, "naming the directory")
	assert.NotContains(t, warned, "rm ", "not a lock file to remove, which may not be there")

	resumed := PipelineConfig{S3Client: &s3.Client{}, S3Bucket: "b", UseRealS3: true, EnableManifest: true,
		ResumeMode: true, ResumeUploadID: "20261231-00000000000000d7"}
	_, err = NewPipeline(&resumed)
	assert.ErrorIs(t, err, resume.ErrLockUnwritable, "a resume can't find the state it continues")
}
