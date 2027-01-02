//go:build integration

package cmd

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestGhostshipRun_RemovesOrphanedParentSnapshots pins #1848 item 4. Each
// cycle saves a snapshot of the version it builds on, the version's whole
// object listing, beside its resume state (#1773). An interrupted cycle's
// stays with its state, and outlives it when the cycle was stopped before
// its first save. Only `cargoship resume clean` removed such orphans, which
// an agent never runs, so they piled up. The agent now removes them as
// `resume clean` does, at its first cycle and once a day after: those no
// state is left for, a day old. A recent one may be a running upload's, and
// one with a state is the resume's.
func TestGhostshipRun_RemovesOrphanedParentSnapshots(t *testing.T) {
	e := newUploadEmulator(t)
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	const orphan, recent, resumable = "20261201-1848000000000001", "20261201-1848000000000002", "20261201-1848000000000003"
	for _, id := range []string{orphan, recent, resumable} {
		require.NoError(t, resume.SaveParentSnapshot(id, &resume.ParentSnapshot{UploadID: "20261130-parent"}))
		t.Cleanup(func() { _ = resume.DeleteParentSnapshotNoting(id, io.Discard) })
	}
	require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: resumable, Bucket: e.bucket, Prefix: "elsewhere",
		StartTime: time.Now().Add(-72 * time.Hour), Settings: &resume.UploadSettings{}}))
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(resumable, io.Discard) })
	twoDaysAgo := time.Now().Add(-48 * time.Hour)
	for _, id := range []string{orphan, resumable} {
		require.NoError(t, os.Chtimes(filepath.Join(dir, id+resume.ParentSnapshotExtension), twoDaysAgo, twoDaysAgo))
	}

	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1848 sweep\n"})
	out, err := runGhostship(t, "run", src, "s3://"+e.bucket+"/gs-sweep-1848", "--writer-id", "w1", "--once",
		"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", t.TempDir())
	require.NoError(t, err, out)

	saved := func(id string) bool {
		t.Helper()
		snap, err := resume.LoadParentSnapshot(id)
		require.NoError(t, err)
		return snap != nil
	}
	assert.False(t, saved(orphan), "a day-old snapshot no state is left for is removed")
	assert.True(t, saved(recent), "a recent one may be a running upload's, which saves its state later")
	assert.True(t, saved(resumable), "one a resume state is left for is the resume's")
	assert.True(t, resume.StateExists(resumable), "states are left alone")
}
