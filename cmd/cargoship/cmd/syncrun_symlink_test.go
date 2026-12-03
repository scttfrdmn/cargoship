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

// TestRunOneSync_SymlinkedRootFails is #1336 for the ghostship cycle: a source
// that is a symbolic link to a directory saw no entries and reported "no
// changes" on every cycle while backing up nothing. It now fails as upload
// does: symbolic links, the root included, aren't followed.
func TestRunOneSync_SymlinkedRootFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "a.txt"), []byte("cargoship-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	_, err := runOneSync(context.Background(), syncRunParams{bucket: "b", prefix: "p", sourcePath: link, force: true})
	if err == nil || !strings.Contains(err.Error(), "nothing to upload: 1 symbolic link skipped") {
		t.Fatalf("runOneSync on a symlinked root: got %v, want a nothing-to-upload error", err)
	}
	// #1359: the refusal names where the link points.
	resolved, rerr := filepath.EvalSymlinks(target)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if want := "the source path " + link + " is a symbolic link to " + resolved; !strings.Contains(err.Error(), want) {
		t.Fatalf("runOneSync on a symlinked root: got %v, want it to contain %q", err, want)
	}
}
