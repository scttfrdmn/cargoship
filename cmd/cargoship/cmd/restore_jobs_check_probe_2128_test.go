package cmd

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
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
