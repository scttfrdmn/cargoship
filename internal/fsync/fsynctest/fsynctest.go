// Package fsynctest watches the fsyncs of a temp-and-rename write in tests
// (#2959): the temp file must be synced, written, before it replaces the
// file, and the directory after.
package fsynctest

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/fsync"
)

// Recorder records the fsyncs of writes to one path.
type Recorder struct {
	t      testing.TB
	path   string
	synced os.FileInfo
	calls  []string
}

// Watch returns a Recorder of the writes to path and the Ops the write under
// test is to make its fsyncs through. Each call is checked as it is made: the
// file synced is a non-empty temp file beside path that hasn't replaced it
// yet, and path is that file when its directory is synced. Each check that
// fails is reported with t.Errorf.
func Watch(t testing.TB, path string) (*Recorder, fsync.Ops) {
	t.Helper()
	r := &Recorder{t: t, path: path}
	return r, fsync.Ops{File: r.file, Dir: r.dir}
}

func (r *Recorder) file(f *os.File) error {
	r.calls = append(r.calls, "file")
	fi, err := f.Stat()
	if err != nil {
		r.t.Errorf("stat the temp file %s: %v", f.Name(), err)
		return err
	}
	if fi.Size() == 0 {
		r.t.Errorf("the temp file %s is synced empty: sync it after it is written", f.Name())
	}
	if filepath.Dir(f.Name()) != filepath.Dir(r.path) {
		r.t.Errorf("the temp file %s isn't beside %s", f.Name(), r.path)
	}
	if cur, err := os.Stat(r.path); err == nil && os.SameFile(cur, fi) {
		r.t.Errorf("%s is synced after it was renamed into place: sync it before the rename", f.Name())
	}
	r.synced = fi
	return f.Sync()
}

func (r *Recorder) dir(dir string) error {
	r.calls = append(r.calls, "dir "+dir)
	cur, err := os.Stat(r.path)
	if err != nil || r.synced == nil || !os.SameFile(cur, r.synced) {
		r.t.Errorf("the directory %s is synced before the synced temp file replaced %s (stat: %v)", dir, r.path, err)
	}
	return nil
}

// Check reports, with t.Errorf, unless the write made exactly the two
// fsyncs, of the temp file and then of path's directory.
func (r *Recorder) Check() {
	r.t.Helper()
	want := []string{"file", "dir " + filepath.Dir(r.path)}
	if !slices.Equal(r.calls, want) {
		r.t.Errorf("fsyncs of the write to %s = %q, want %q", r.path, r.calls, want)
	}
}
