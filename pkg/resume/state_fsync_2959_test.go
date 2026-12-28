package resume

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/fsync"
	"github.com/scttfrdmn/cargoship/internal/fsync/fsynctest"
)

// TestWriteAtomic_FsyncsBeforeAndAfterTheRename pins #2959 for an upload's
// resume state and parent snapshot: writeAtomic renamed the temp file into
// place with no fsync, so after a power loss, the very case resume is for,
// the state could come back zero-length or stale, without the multipart
// uploads it records. The temp file is synced before the rename and the
// directory after it, and a failed sync fails the save.
func TestWriteAtomic_FsyncsBeforeAndAfterTheRename(t *testing.T) {
	dir := t.TempDir()
	modes := func(ops fsync.Ops) fileModes {
		return fileModes{chmod: os.Chmod, warn: io.Discard, dir: dir, upload: "u", warned: new(bool), fsync: ops}
	}
	final := filepath.Join(dir, "u"+StateFileExtension)
	r, ops := fsynctest.Watch(t, final)
	require.NoError(t, writeAtomic(final, final+".tmp", []byte(`{"upload_id":"u"}`), modes(ops), nil))
	r.Check()

	boom := errors.New("injected fsync failure")
	other := filepath.Join(dir, "v"+StateFileExtension)
	require.ErrorIs(t, writeAtomic(other, other+".tmp", []byte(`{}`),
		modes(fsync.Ops{File: func(*os.File) error { return boom }}), nil), boom)
	_, err := os.Stat(other)
	assert.ErrorIs(t, err, os.ErrNotExist, "a temp file that wasn't synced isn't renamed into place")
	_, err = os.Stat(other + ".tmp")
	assert.ErrorIs(t, err, os.ErrNotExist, "nor left behind")
	// #2960 review round 2: once the state is renamed into place, a directory
	// sync that fails doesn't fail the save.
	require.NoError(t, writeAtomic(final, final+".tmp", []byte(`{"upload_id":"u","n":2}`),
		modes(fsync.Ops{Dir: func(string) error { return boom }}), nil))
	got, err := os.ReadFile(final) //nolint:gosec // the test's own temp dir
	require.NoError(t, err)
	assert.JSONEq(t, `{"upload_id":"u","n":2}`, string(got))
}

// TestWriteAtomic_WarnsOfADirectorySyncFailureAndALooseMode pins #2960
// review round 2, item 4: a directory sync that failed after the rename
// returned before warnNotPrivate, so the warning that other users may read
// the state was skipped. Both are warned of now, and the save succeeds.
func TestWriteAtomic_WarnsOfADirectorySyncFailureAndALooseMode(t *testing.T) {
	dir := t.TempDir()
	var warned bytes.Buffer
	modes := fileModes{
		chmod: func(string, os.FileMode) error { return errors.New("injected chmod failure") },
		warn:  &warned, dir: dir, upload: "u", warned: new(bool),
		fsync: fsync.Ops{Dir: func(string) error { return errors.New("injected fsync failure") }},
	}
	final := filepath.Join(dir, "u"+StateFileExtension)
	assert.NoError(t, writeAtomic(final, final+".tmp", []byte(`{"upload_id":"u"}`), modes, nil))
	assert.Contains(t, warned.String(), "other users of this machine may be able to read it")
	assert.Contains(t, warned.String(), "injected chmod failure")
	assert.Contains(t, warned.String(), "couldn't be synced")
	assert.Contains(t, warned.String(), "injected fsync failure")
}
