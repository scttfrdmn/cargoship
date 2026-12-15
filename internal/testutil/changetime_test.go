package testutil

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestVolumeKeepsChangeTime: every Unix file system keeps a change time, and
// a Windows volume is judged by its file system's name, which it gives.
func TestVolumeKeepsChangeTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.dat")
	if err := os.WriteFile(path, []byte("cargoship-test 2418"), 0o600); err != nil {
		t.Fatal(err)
	}
	keeps, fileSystem, err := VolumeKeepsChangeTime(path)
	if err != nil {
		t.Fatalf("VolumeKeepsChangeTime: %v", err)
	}
	t.Logf("keeps %v, file system %q", keeps, fileSystem)
	if runtime.GOOS != "windows" {
		if !keeps || fileSystem != "" {
			t.Fatalf("got (%v, %q), want (true, \"\")", keeps, fileSystem)
		}
		return
	}
	if fileSystem == "" {
		t.Fatal("a Windows volume names its file system")
	}
	if want := fileSystem == "NTFS" || fileSystem == "ReFS"; keeps != want {
		t.Fatalf("%s: keeps %v, want %v", fileSystem, keeps, want)
	}
	if _, _, err := VolumeKeepsChangeTime(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("a path that isn't there is an error")
	}
}
