package fsync

import (
	"errors"
	"os"
	"path/filepath"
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
