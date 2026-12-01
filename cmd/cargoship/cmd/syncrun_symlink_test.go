package cmd

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestRunOneSync_SymlinkOnlyTreeFails is #1239 for the ghostship cycle: a
// watched tree of symlinks only reported "no changes" on every cycle while
// backing up nothing.
func TestRunOneSync_SymlinkOnlyTreeFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	target := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(target, []byte("cargoship-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(target, filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	// force skips the S3 read, and the scan fails before anything else runs.
	_, err := runOneSync(context.Background(), syncRunParams{bucket: "b", prefix: "p", sourcePath: dir, force: true})
	if err == nil || !strings.Contains(err.Error(), "nothing to upload: 1 symbolic link skipped") {
		t.Fatalf("runOneSync on a tree of one symlink: got %v, want a nothing-to-upload error", err)
	}
}
