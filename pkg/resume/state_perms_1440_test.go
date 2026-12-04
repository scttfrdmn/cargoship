package resume

import (
	"os"
	"runtime"
	"testing"
	"time"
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

	state := &UploadState{UploadID: "20261204-perms1440", StartTime: time.Now(), KMSKeyID: "alias/cargoship-test", EncryptManifest: true}
	if err := SaveState(state); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = DeleteState(state.UploadID) })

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
