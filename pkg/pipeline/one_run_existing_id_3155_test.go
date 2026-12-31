package pipeline

import (
	"fmt"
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
// review, rounds 9 and 10. Until round 8, a fleet agent in a container that
// couldn't write its state directory went on with a warning each cycle, and
// uploaded. Each cycle is refused now, so the refusal names the state
// directory, as resolved, and what to mount: a directory the agent's uid
// can write at the one that holds it. Round 9's refusal blamed the compose
// file's cargoship-state volume, a cause it can't see
// (TestContainerStateFix_NamesTheStateDirectoryAsResolved).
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
	assert.ErrorContains(t, err, fmt.Sprintf("In a container, as a fleet agent's, mount a directory uid %d can "+
		"write at %s, which holds the state directory, %s,", os.Getuid(), filepath.Dir(dir), dir))
	assert.NotContains(t, err.Error(), "cargoship-state", "it names no cause it can't see")
}

// TestContainerStateFix_NamesTheStateDirectoryAsResolved pins #3155 review,
// round 10, item 1. Round 9's advice for a fleet agent run as another uid
// than the image's, as user: "1027:100", was to bind-mount a directory at
// ~/.cargoship in place of the compose file's cargoship-state volume, which
// uid 65532 owns, as if that were why. The image sets no HOME, and has no
// passwd entry for such a uid, so Docker gives it HOME=/: its state
// directory is /.cargoship/state, on the compose file's read-only root
// filesystem, and a mount at /home/cargoship/.cargoship does nothing for
// it. The advice names the directories as resolved, and no cause it can't
// see.
func TestContainerStateFix_NamesTheStateDirectoryAsResolved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a fleet agent's container is Linux; on Windows the home directory is USERPROFILE")
	}
	for _, tc := range []struct{ name, home, mount, state string }{
		{"a uid the image has no passwd entry for", "/", "/.cargoship", "/.cargoship/state"},
		{"the image's user", "/home/cargoship", "/home/cargoship/.cargoship", "/home/cargoship/.cargoship/state"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", tc.home)
			fix := containerStateFix()
			assert.Equal(t, fmt.Sprintf(". In a container, as a fleet agent's, mount a directory uid %d can write "+
				"at %s, which holds the state directory, %s, and the agent's manifest cache and config baseline, or "+
				"run the agent as the image's user, as the compose file `ghostship init` writes does",
				os.Getuid(), tc.mount, tc.state), fix)
			assert.NotContains(t, fix, "65532", "it names no cause it can't see")
			assert.NotContains(t, fix, "cargoship-state")
		})
	}
}
