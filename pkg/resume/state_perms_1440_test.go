package resume

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSaveState_IsPrivate pins #1440: the state directory was 0755 and each
// state file 0644, so any local user could read an upload's KMS key ID, bucket,
// prefix and file names, also for --encrypt-manifest uploads. The directory is
// now 0700 and the file 0600, and a directory an older version created is
// tightened on the next save. Windows has no Unix mode bits to check.
func TestSaveState_IsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows doesn't keep Unix mode bits")
	}
	dir, err := GetStateDir()
	if err != nil {
		t.Fatal(err)
	}
	// As a version before v0.51.0 left it.
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // the old mode, under test
		t.Fatal(err)
	}

	state := &UploadState{UploadID: "20261204-perms1440", StartTime: time.Now(), KMSKeyID: "alias/cargoship-test",
		EncryptManifest: true, Settings: &UploadSettings{}}
	if err := SaveState(state); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = RemoveStateAsAsked(state.UploadID, io.Discard) })

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Errorf("state directory mode %o, want 0700", got)
	}
	path, err := statePath(dir, state.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("state file mode %o, want 0600", got)
	}
}

// TestSaveState_TightensAnOlderStateFile pins #1440 for the files: a state
// file and a parent snapshot an older version wrote 0644, and the temp file of
// a save that crashed, which os.WriteFile keeps the mode of, are each 0600
// after the next save. Windows has no Unix mode bits to check.
func TestSaveState_TightensAnOlderStateFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows doesn't keep Unix mode bits")
	}
	dir, err := GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.Chmod(dir, 0o755)) //nolint:gosec // the old mode, under test
	id := "20261215-perms1440-files"
	t.Cleanup(func() { _ = RemoveStateAsAsked(id, io.Discard) })

	state, err := statePath(dir, id)
	require.NoError(t, err)
	stateTemp := strings.TrimSuffix(state, StateFileExtension) + StateTempExtension
	snap, err := parentSnapshotPath(dir, id)
	require.NoError(t, err)
	snapTemp := snap + ".tmp"
	t.Cleanup(func() { _ = os.Remove(stateTemp); _ = os.Remove(snapTemp) })
	// #3170 review, round 3: the state and the snapshot are ones this
	// release reads, as a save never writes over one a read refuses; the
	// temp files are what a crashed save left.
	require.NoError(t, SaveState(&UploadState{UploadID: id, StartTime: time.Now(), Settings: &UploadSettings{}}))
	require.NoError(t, SaveParentSnapshot(id, &ParentSnapshot{UploadID: id, Objects: map[string]string{"k": "e"}}))
	for _, old := range []string{stateTemp, snapTemp} {
		require.NoError(t, os.WriteFile(old, []byte("{}"), 0o600))
	}
	require.NoError(t, os.Chmod(dir, 0o755)) //nolint:gosec // the old mode, under test
	for _, old := range []string{state, stateTemp, snap, snapTemp} {
		require.NoError(t, os.Chmod(old, 0o644)) //nolint:gosec // the old mode, under test
	}

	require.NoError(t, SaveState(&UploadState{UploadID: id, StartTime: time.Now(), KMSKeyID: "alias/cargoship-test",
		Settings: &UploadSettings{}}))
	require.NoError(t, SaveParentSnapshot(id, &ParentSnapshot{UploadID: id, Objects: map[string]string{"k": "e"}}))

	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, "0700", fmt.Sprintf("%04o", info.Mode().Perm()), "state directory")
	for _, f := range []string{state, snap} {
		info, err := os.Stat(f)
		require.NoError(t, err)
		assert.Equal(t, "0600", fmt.Sprintf("%04o", info.Mode().Perm()), filepath.Base(f))
	}
	for _, f := range []string{stateTemp, snapTemp} {
		_, err := os.Stat(f)
		assert.ErrorIs(t, err, fs.ErrNotExist, "%s was renamed over its file", filepath.Base(f))
	}
}

// TestSaveState_SavesWhatItCantMakePrivate pins #1440's fallback: a state
// directory or file whose mode can't be set (one another user owns, or a file
// system that keeps no modes) failed the save, so the run kept no state to
// resume. The state is saved now, and the save warns that other users may
// read it, once for a run, which saves its state every 30 s.
func TestSaveState_SavesWhatItCantMakePrivate(t *testing.T) {
	var warn bytes.Buffer
	var tried []string
	modes := fileModes{
		chmod: func(name string, _ os.FileMode) error {
			tried = append(tried, filepath.Base(name))
			return &fs.PathError{Op: "chmod", Path: name, Err: fs.ErrPermission}
		},
		warn: &warn,
	}
	dir, err := GetStateDir()
	require.NoError(t, err)
	id := "20261215-perms1440-nochmod"
	t.Cleanup(func() { _ = RemoveStateAsAsked(id, io.Discard) })

	state := &UploadState{UploadID: id, StartTime: time.Now(), Bucket: "b", KMSKeyID: "alias/cargoship-test",
		Settings: &UploadSettings{}}
	require.NoError(t, saveState(state, modes))
	require.NoError(t, saveState(state, modes), "a second save of the run")
	loaded, err := LoadState(id)
	require.NoError(t, err)
	assert.Equal(t, "alias/cargoship-test", loaded.KMSKeyID)
	assert.Contains(t, tried, filepath.Base(dir), "the directory wasn't tightened")
	assert.Contains(t, tried, id+StateTempExtension, "the temp file wasn't tightened")
	assert.Equal(t, 1, strings.Count(warn.String(), "Warning"), "one warning a run:\n%s", warn.String())
	assert.Contains(t, warn.String(), dir)
	assert.Contains(t, warn.String(), "other users of this machine may be able to read")
	assert.Contains(t, warn.String(), id)

	warn.Reset()
	_, err = saveParentSnapshot(id, &ParentSnapshot{UploadID: id, Objects: map[string]string{"k": "e"}}, modes, false)
	require.NoError(t, err)
	snap, err := LoadParentSnapshot(id)
	require.NoError(t, err)
	require.NotNil(t, snap)
	assert.Equal(t, "e", snap.Objects["k"])
	assert.Equal(t, 1, strings.Count(warn.String(), "Warning"), warn.String())
	assert.Contains(t, warn.String(), id)
}

// TestSaveState_WarnsOnlyOfASavedState pins #1440's review: the warning that
// other users may read the state says it is saved, and it was written as soon
// as a chmod failed, before the write, so a save that then failed warned of a
// state it never saved. It warns once the state is saved, and not otherwise.
func TestSaveState_WarnsOnlyOfASavedState(t *testing.T) {
	var warn bytes.Buffer
	modes := fileModes{
		chmod: func(name string, _ os.FileMode) error {
			return &fs.PathError{Op: "chmod", Path: name, Err: fs.ErrPermission}
		},
		warn: &warn,
	}
	dir, err := GetStateDir()
	require.NoError(t, err)
	id := "20261215-perms1440-unsaved"
	state, err := statePath(dir, id)
	require.NoError(t, err)
	snap, err := parentSnapshotPath(dir, id)
	require.NoError(t, err)
	// A directory where each file goes, so the save's rename fails.
	for _, final := range []string{state, snap} {
		require.NoError(t, os.MkdirAll(filepath.Join(final, "x"), 0o700))
		t.Cleanup(func() { _ = os.RemoveAll(final) })
	}

	require.Error(t, saveState(&UploadState{UploadID: id, StartTime: time.Now(), Settings: &UploadSettings{}}, modes))
	assert.Empty(t, warn.String(), "a state save that failed warned of a saved state")
	_, err = saveParentSnapshot(id, &ParentSnapshot{UploadID: id}, modes, false)
	require.Error(t, err)
	assert.Empty(t, warn.String(), "a snapshot save that failed warned of a saved state")
}
