//go:build e2e

// End-to-end regression for #984: dvc status compares each manifest entry
// with the local file at the entry's path relative to the upload's source, and
// an entry with no MD5 to compare reports so instead of "unchanged".
//
// Entries record the absolute path walked at upload, and dvc status joined
// that onto LOCAL_PATH, so it looked for <LOCAL_PATH>/<absolute path> and
// reported every file "missing".
package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// dvcStatuses runs dvc status --json and returns each entry's status by base
// name.
func dvcStatuses(t *testing.T, localPath, url string) map[string]string {
	t.Helper()
	out := runCargoship(t, "dvc", "status", localPath, url, "--region", "us-east-1", "--json")
	var rows []struct {
		Path   string `json:"path"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("dvc status --json is not a JSON list: %v\n%s", err, out)
	}
	got := map[string]string{}
	for _, r := range rows {
		got[filepath.Base(r.Path)] = r.Status
	}
	return got
}

// TestDVCStatus_ComparesBySourceRelativePath: with no MD5s recorded
// (--no-file-checksums), a file still present can't be compared and says so,
// and a deleted one is missing.
func TestDVCStatus_ComparesBySourceRelativePath(t *testing.T) {
	const bucket = "dvc-status-e2e"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeFile(t, filepath.Join(src, "kept.txt"), "cargoship-dvc-status-kept\n")
	writeFile(t, filepath.Join(src, "sub", "gone.txt"), "cargoship-dvc-status-gone\n")
	dest := "s3://" + bucket + "/archives"
	out := runCargoship(t, "upload", src, dest, "--region", "us-east-1", "--no-file-checksums")
	url := dest + "/uploads/" + extractUploadID(t, out)

	if err := os.Remove(filepath.Join(src, "sub", "gone.txt")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	got := dvcStatuses(t, src, url)
	want := map[string]string{"kept.txt": "cannot compare (no checksum)", "gone.txt": "missing"}
	for name, status := range want {
		if got[name] != status {
			t.Errorf("dvc status %s = %q, want %q (all: %v)", name, got[name], status, got)
		}
	}
}
