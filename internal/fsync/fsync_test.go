package fsync

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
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

func TestOps_SyncDirOfAMissingDirectoryFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SyncDir does nothing on Windows")
	}
	missing := filepath.Join(t.TempDir(), "gone")
	err := Ops{}.SyncDir(missing)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SyncDir(%s) = %v, want a not-exist error", missing, err)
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
