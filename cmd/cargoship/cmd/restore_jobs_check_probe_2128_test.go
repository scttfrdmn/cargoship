package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// TestJobRefusal_ACollisionOnAFailedProbe pins #2128 review through the
// check's own path, on macOS, where the restore takes a destination whose
// probe fails to ignore case, as its filesystems do. A job of Foo.txt and
// foo.txt whose destination is read-only during the check, so the probe
// can't write there, is left pending, and the check says why. With the
// destination writable again, on a volume that ignores case, the same job
// is marked failed. pkg/manifest pins the same on every platform, through
// its probe seam (TestRestoreRefusal_ACollisionOnAFailedProbe).
func TestJobRefusal_ACollisionOnAFailedProbe(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only on macOS does a probe that fails assume case is ignored, and a read-only directory fail it")
	}
	if os.Geteuid() == 0 {
		t.Skip("root writes in a read-only directory")
	}
	job, load := jobRefusalCase(t)
	m, err := load(t.Context(), "b", "p", "u1", false)
	require.NoError(t, err)
	m.Files = []manifest.FileEntry{{Path: "/src/Foo.txt", Size: 1, ChunkID: 0, S3Key: "c0.tar.zst"},
		{Path: "/src/foo.txt", Size: 1, ChunkID: 0, S3Key: "c0.tar.zst"}}
	job.Selection = restore.SelectionCriteria{FilePaths: []string{"/src/Foo.txt", "/src/foo.txt"}}
	job.Status = restore.JobStatusPendingGlacier
	store := checkStore2128(t, job)
	check := func() (string, *restore.Job, error) {
		t.Helper()
		refusal, unchecked := jobRefusal(context.Background(), job, load)
		require.NoError(t, unchecked)
		require.ErrorIs(t, refusal, manifest.ErrOutputCollision)
		said := failUnliftable(store, job, &downloadRefusedError{job: job.ID, frozen: 1, refusal: refusal})
		got, err := store.Load(job.ID)
		require.NoError(t, err)
		return said, got, refusal
	}

	require.NoError(t, os.Chmod(job.OutputDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(job.OutputDir, 0o700) })
	said, got, refusal := check()
	assert.ErrorIs(t, refusal, manifest.ErrProbeFailed)
	assert.ErrorIs(t, refusal, os.ErrPermission, "the probe's error")
	assert.Contains(t, said, "rests on a probe of the destination that failed, so the job stays pending")
	assert.Equal(t, restore.JobStatusPendingGlacier, got.Status)
	// Its download, refused the same way, leaves it ready.
	job.Status = restore.JobStatusDownloading
	err = downloadFailed(store, job, refusal)
	assert.ErrorContains(t, err, "permission denied")
	assert.ErrorContains(t, err, "download it again once the destination can be written, or to another destination with --output")
	got, loadErr := store.Load(job.ID)
	require.NoError(t, loadErr)
	assert.Equal(t, restore.JobStatusReady, got.Status, "the download leaves the job ready")
	job.Status = restore.JobStatusPendingGlacier
	require.NoError(t, store.Save(job))

	require.NoError(t, os.Chmod(job.OutputDir, 0o700))
	probe := filepath.Join(job.OutputDir, "Case-Probe-2128")
	require.NoError(t, os.WriteFile(probe, nil, 0o600))
	_, statErr := os.Stat(filepath.Join(job.OutputDir, "case-probe-2128"))
	require.NoError(t, os.Remove(probe))
	if statErr != nil {
		t.Skip("this volume keeps case: no pair of these collides once the probe answers")
	}
	said, got, refusal = check()
	assert.NotErrorIs(t, refusal, manifest.ErrProbeFailed, "the probe answered")
	assert.Contains(t, said, "no flag lifts that, so the job is marked failed")
	assert.Equal(t, restore.JobStatusFailed, got.Status)
}

// TestDownloadFailed pins what a ready job's download does when its restore
// is refused or fails (downloadFailed). A refusal a flag lifts leaves the
// job ready (#915), a bad --keep-copy as a usage error (#2017). #2128
// review: two files at one path only by an answer assumed because a probe of
// the destination failed (manifest.ErrProbeFailed) leave it ready too, and
// the error names the probe's and says to download it again once the
// destination can be written: the retrieval is paid for, and its restored
// copies expire, so a failed job would throw away a download the user could
// still make. Two files at one path otherwise, or any other failure, mark it
// failed.
func TestDownloadFailed(t *testing.T) {
	const again = "; download it again once the destination can be written, or to another destination with --output"
	collided := fmt.Errorf("%w: 1 output path collision(s), so a file would be silently lost", manifest.ErrOutputCollision)
	assumed := fmt.Errorf("%w; %w, so the restore assumed it ignores case: case probe: %w", collided, manifest.ErrProbeFailed,
		os.ErrPermission)
	badKeep := fmt.Errorf("%w: --keep-copy c:/a names no copy", manifest.ErrKeepCopy)
	for _, tc := range []struct {
		name   string
		err    error
		ready  bool
		usage  bool
		hinted bool // says to download it again
	}{
		{"files already there", fmt.Errorf("%w: …", manifest.ErrExistingFiles), true, false, false},
		{"an older version's name for a newer's", fmt.Errorf("%w: …", manifest.ErrSupersededNames), true, false, false},
		{"copies of one file no --keep-copy chooses", fmt.Errorf("%w: …", manifest.ErrTwoCopies), true, false, false},
		{"a --keep-copy that names no copy", badKeep, true, true, false},
		{"two files at one path", collided, false, false, false},
		{"a manifest it can't read", errors.New("load manifest: access denied"), false, false, false},
		{"two files at one path, on a probe that failed", assumed, true, false, true},
		{"two files at one path, on a probe that failed, beside a bad --keep-copy", errors.Join(badKeep, assumed), true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &restore.Job{ID: "0123456789abcdef", Status: restore.JobStatusDownloading,
				S3URL: "s3://b/p/uploads/u1", UploadID: "u1", Prefix: "p", OutputDir: t.TempDir()}
			store := checkStore2128(t, job)
			err := downloadFailed(store, job, tc.err)
			require.Error(t, err)
			assert.ErrorIs(t, err, tc.err)
			got, loadErr := store.Load(job.ID)
			require.NoError(t, loadErr)
			if !tc.ready {
				assert.Equal(t, restore.JobStatusFailed, got.Status)
				assert.Equal(t, tc.err.Error(), got.Error)
				assert.EqualError(t, err, "restore failed: "+tc.err.Error())
				return
			}
			assert.Equal(t, restore.JobStatusReady, got.Status, "the job stays ready")
			assert.Empty(t, got.Error)
			assert.Equal(t, tc.usage, errors.Is(err, ErrUsage), "a usage error")
			assert.NotContains(t, err.Error(), "restore failed")
			if tc.hinted {
				assert.ErrorIs(t, err, os.ErrPermission, "the probe's error")
				assert.True(t, strings.HasSuffix(err.Error(), again), "%q ends %q", err, again)
			} else {
				assert.NotContains(t, err.Error(), "download it again")
			}
		})
	}
}
