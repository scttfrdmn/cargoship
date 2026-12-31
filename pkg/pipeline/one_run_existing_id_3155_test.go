package pipeline

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestNewPipeline_EveryRunRefusesALockItCantTake pins #3155 review, rounds
// 7 and 8: a run that can't take the lock of its upload's runs is refused,
// before it stores anything, naming the fix. Round 7: a resume, and a
// config a start-over left (ResumeMode cleared, UploadID the upload's),
// which was taken for a fresh run's. Round 8: a fresh run too. It went on
// without the lock, with a warning, and left no lock file; once the state
// directory was fixed, as the warning said, while it still ran, a delete
// took a lock nothing held, and deleted what the run was storing.
func TestNewPipeline_EveryRunRefusesALockItCantTake(t *testing.T) {
	const id = "20261231-00000000000000a7"
	noHome := func(t *testing.T) string {
		t.Setenv("HOME", "")
		t.Setenv("USERPROFILE", "")
		t.Setenv("home", "") // plan9
		return "set HOME"
	}
	stateOfMode := func(mode os.FileMode) func(t *testing.T) string {
		return func(t *testing.T) string {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("a mode keeps a directory from its owner only on Unix, and never from root")
			}
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			dir := filepath.Join(home, ".cargoship", "state")
			require.NoError(t, os.MkdirAll(dir, 0o700))
			require.NoError(t, os.Chmod(dir, mode))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			return "chmod 700 "
		}
	}
	for _, c := range []struct {
		name  string
		setup func(t *testing.T) string // returns the fix the refusal names
		cfg   PipelineConfig
	}{
		{"a fresh run with no home directory", noHome, PipelineConfig{}},
		{"a fresh run with a state directory it can't write", stateOfMode(0o500), PipelineConfig{}},
		{"a fresh run with a state directory it can't search", stateOfMode(0), PipelineConfig{}},
		{"a resume, or one that finds no saved progress and starts over", noHome,
			PipelineConfig{ResumeMode: true, ResumeUploadID: id}},
		{"the config a start-over leaves", noHome, PipelineConfig{UploadID: id, ResumeUploadID: id}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fix := c.setup(t)
			cfg := c.cfg
			cfg.S3Client, cfg.S3Bucket, cfg.UseRealS3, cfg.EnableManifest = &s3.Client{}, "b", true, true
			var p *Pipeline
			var err error
			warned := captureStderr(t, func() { p, err = NewPipeline(&cfg) })
			if err == nil {
				_ = p.Close()
			}
			require.ErrorIs(t, err, resume.ErrLockUnwritable, "a run is refused without the lock of its upload's runs")
			assert.ErrorContains(t, err, "nothing was stored")
			assert.ErrorContains(t, err, fix, "and the refusal names the fix")
			assert.NotContains(t, warned, "runs without the lock")
		})
	}
}

// TestNewPipeline_ARefusalForTheLockSaysWhatToMountInAContainer pins #3155
// review, round 9, item 3. Until round 8, a fleet agent in a container run
// as a user that can't write its state directory went on with a warning
// each cycle, and uploaded. That is a user other than the image's (as
// user: "1027:100") over the compose file's cargoship-state volume, which
// uid 65532 owns, or one with no home directory mounted. Each cycle is
// refused now, so the refusal names the state directory and what to mount
// there: a home directory, or a state directory, that the user can write.
func TestNewPipeline_ARefusalForTheLockSaysWhatToMountInAContainer(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a mode keeps a directory from its owner only on Unix, and never from root")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".cargoship", "state")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	cfg := PipelineConfig{S3Client: &s3.Client{}, S3Bucket: "b", UseRealS3: true, EnableManifest: true}
	p, err := NewPipeline(&cfg)
	if err == nil {
		_ = p.Close()
	}
	require.ErrorIs(t, err, resume.ErrLockUnwritable)
	assert.ErrorContains(t, err, "In a container, as a fleet agent's, bind-mount a home directory this user can "+
		"write, or a directory it can write at "+dir)
	assert.ErrorContains(t, err, "cargoship-state volume", "and why the compose file's volume isn't enough")
}
