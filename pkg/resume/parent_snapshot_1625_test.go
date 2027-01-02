package resume

import (
	"io"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParentSnapshot pins #1625's parent snapshot: saved beside the state
// file, private as it is (#1440), loaded back, skipped by ListStates, and
// removed with the state. An upload that saved none loads nil, without an
// error; a corrupted one is an error; an ID that would place the file outside
// the state directory is refused (#921).
func TestParentSnapshot(t *testing.T) {
	const id = "20261205-snapshot"
	snap := &ParentSnapshot{UploadID: "20261205-parent", Objects: map[string]string{
		"p/uploads/20261205-parent/manifest.json": `"etag-1"`,
		"p/uploads/20261205-parent/chunk-0.tar":   `"etag-2"`,
	}}

	got, err := LoadParentSnapshot(id)
	require.NoError(t, err)
	assert.Nil(t, got, "none saved")

	require.NoError(t, SaveParentSnapshot(id, snap))
	t.Cleanup(func() { _ = RemoveStateAsAsked(id, io.Discard) })
	got, err = LoadParentSnapshot(id)
	require.NoError(t, err)
	assert.Equal(t, snap, got)

	dir, err := GetStateDir()
	require.NoError(t, err)
	path, err := parentSnapshotPath(dir, id)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	require.NoError(t, SaveState(&UploadState{UploadID: id, StartTime: time.Now(), SourceDir: t.TempDir(),
		Bucket: "b", Prefix: "p", Settings: &UploadSettings{}}))
	states, _, err := ListStates()
	require.NoError(t, err)
	seen := 0
	for _, s := range states {
		if s.UploadID == id {
			seen++
		}
	}
	assert.Equal(t, 1, seen, "the snapshot isn't a state")

	require.NoError(t, DeleteStateNoting(id, NotesTo(io.Discard)))
	got, err = LoadParentSnapshot(id)
	require.NoError(t, err)
	assert.Nil(t, got, "removed with the state")
	require.NoError(t, DeleteParentSnapshotNoting(id, io.Discard), "removing none is no error")

	require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
	_, err = LoadParentSnapshot(id)
	assert.ErrorContains(t, err, "corrupted")

	assert.Error(t, SaveParentSnapshot("../x", snap))
	_, err = LoadParentSnapshot("../x")
	assert.Error(t, err)
	assert.Error(t, SaveParentSnapshot(id, nil))
}
