package resume

import (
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
	require.ErrorIs(t, writeAtomic(final, final+".tmp", []byte(`{}`),
		modes(fsync.Ops{Dir: func(string) error { return boom }}), nil), boom)
}
