package fsync

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestOps_ZeroValueSyncsWithTheOS(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Create(filepath.Join(dir, "x.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString("data"); err != nil {
		t.Fatal(err)
	}
	var o Ops
	if err := o.SyncFile(f); err != nil {
		t.Errorf("SyncFile: %v", err)
	}
	if err := o.SyncDir(dir); err != nil {
		t.Errorf("SyncDir: %v", err)
	}
}

// TestOps_SyncDirOfADirectoryItCantOpenIsNoError pins #2960 review round
// 2, item 5: the sync of a directory is best-effort, so a directory that
// can't be opened, as one that is gone, is no error.
func TestOps_SyncDirOfADirectoryItCantOpenIsNoError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone")
	if err := (Ops{}).SyncDir(missing); err != nil {
		t.Fatalf("SyncDir(%s) = %v, want no error", missing, err)
	}
}

func TestOps_SetFieldsReplaceTheSyncs(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Create(filepath.Join(dir, "x.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	boom := errors.New("boom")
	var gotFile *os.File
	var gotDir string
	o := Ops{
		File: func(f *os.File) error { gotFile = f; return boom },
		Dir:  func(d string) error { gotDir = d; return boom },
	}
	if err := o.SyncFile(f); !errors.Is(err, boom) || gotFile != f {
		t.Errorf("SyncFile = %v on %v, want boom on %v", err, gotFile, f)
	}
	if err := o.SyncDir(dir); !errors.Is(err, boom) || gotDir != dir {
		t.Errorf("SyncDir = %v on %q, want boom on %q", err, gotDir, dir)
	}
}

// TestOps_SyncFileTakesAnUnsupportedAnswerAsSynced pins #2960 review round
// 2: a filesystem that can't fsync a file at all (EINVAL, ENOTSUP,
// EOPNOTSUPP or ENOSYS) failed every write at the sites that made no sync in
// v0.55.0, where the write went ahead. It has nothing to flush, so that is
// success; any other answer, EIO say, still fails.
func TestOps_SyncFileTakesAnUnsupportedAnswerAsSynced(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "x.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	for _, tc := range []struct {
		err    error
		synced bool
	}{
		{syscall.EINVAL, true},
		{syscall.ENOTSUP, true},
		{syscall.EOPNOTSUPP, true},
		{syscall.ENOSYS, true},
		{&os.PathError{Op: "sync", Path: f.Name(), Err: syscall.EOPNOTSUPP}, true},
		{syscall.EIO, false},
		{syscall.ENOSPC, false},
	} {
		got := Ops{File: func(*os.File) error { return tc.err }}.SyncFile(f)
		if tc.synced && got != nil {
			t.Errorf("SyncFile answered %v = %v, want success: the filesystem can't sync", tc.err, got)
		}
		if !tc.synced && !errors.Is(got, tc.err) {
			t.Errorf("SyncFile answered %v = %v, want it", tc.err, got)
		}
	}
}

// TestOps_SyncFileStrictTakesNoAnswerAsSynced pins the strict file sync of
// the files v0.55.0 synced (#2959): unlike SyncFile, it returns every error,
// a filesystem's that can't sync too.
func TestOps_SyncFileStrictTakesNoAnswerAsSynced(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "x.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	for _, want := range []error{syscall.EINVAL, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOSYS, syscall.EIO} {
		if got := (Ops{File: func(*os.File) error { return want }}).SyncFileStrict(f); !errors.Is(got, want) {
			t.Errorf("SyncFileStrict answered %v = %v, want it", want, got)
		}
	}
	if err := (Ops{}).SyncFileStrict(f); err != nil {
		t.Errorf("SyncFileStrict of a regular file = %v", err)
	}
}
