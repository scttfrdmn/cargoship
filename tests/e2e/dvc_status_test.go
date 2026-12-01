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
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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

// TestDVCStatus_UnchangedModifiedMissing runs dvc status against an upload
// that records each file's MD5 (#987, compared by #984), stored both ways
// (direct objects and packed chunks). Every file first reads "unchanged".
// Then one file is rewritten in place with its size and modification time
// kept, which only the content hash can see; one is rewritten plainly; and
// one is deleted.
func TestDVCStatus_UnchangedModifiedMissing(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int // per file; 6 MiB defeats the direct-upload heuristic
	}{{"direct", 64}, {"chunked", 6 << 20}} {
		t.Run(tc.name, func(t *testing.T) {
			bucket := "dvc-status-states-" + tc.name
			if err := createBucket(substrateURL, bucket); err != nil {
				t.Fatalf("create bucket: %v", err)
			}
			src := t.TempDir()
			names := []string{"steady.dat", "inplace.dat", "grown.dat", "sub/gone.dat"}
			for i, rel := range names {
				// A fixed text prefix, so no file opens with a magic number.
				data := []byte(fmt.Sprintf("cargoship-dvc-status-%d-", i))
				for len(data) < tc.size {
					data = append(data, byte((len(data)*(i+5))%251))
				}
				p := filepath.Join(src, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.WriteFile(p, data, 0o644); err != nil {
					t.Fatalf("write %s: %v", rel, err)
				}
			}
			dest := "s3://" + bucket + "/archives"
			out := runCargoship(t, "upload", src, dest, "--region", "us-east-1")
			id := extractUploadID(t, out)
			url := dest + "/uploads/" + id
			if chunked := len(readUploadManifest(t, bucket, "archives", id).Chunks) > 0; chunked != (tc.name == "chunked") {
				t.Fatalf("the upload took the wrong path: chunked=%v", chunked)
			}

			want := map[string]string{"steady.dat": "unchanged", "inplace.dat": "unchanged",
				"grown.dat": "unchanged", "gone.dat": "unchanged"}
			if got := dvcStatuses(t, src, url); !reflect.DeepEqual(got, want) {
				t.Fatalf("before any change: dvc status = %v, want %v", got, want)
			}

			// In place: same size, same modification time, one byte different.
			inplace := filepath.Join(src, "inplace.dat")
			fi, err := os.Stat(inplace)
			if err != nil {
				t.Fatalf("stat: %v", err)
			}
			data, err := os.ReadFile(inplace)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			data[len(data)/2] ^= 0x01
			if err := os.WriteFile(inplace, data, 0o644); err != nil {
				t.Fatalf("rewrite: %v", err)
			}
			if err := os.Chtimes(inplace, fi.ModTime(), fi.ModTime()); err != nil {
				t.Fatalf("chtimes: %v", err)
			}
			if after, err := os.Stat(inplace); err != nil || after.Size() != fi.Size() || !after.ModTime().Equal(fi.ModTime()) {
				t.Fatalf("the in-place edit must keep size and mtime: %v", err)
			}
			// Plainly: appended to.
			f, err := os.OpenFile(filepath.Join(src, "grown.dat"), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			if _, err := f.WriteString("cargoship-dvc-status-appended\n"); err != nil {
				t.Fatalf("append: %v", err)
			}
			if err := f.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
			if err := os.Remove(filepath.Join(src, "sub", "gone.dat")); err != nil {
				t.Fatalf("remove: %v", err)
			}

			want = map[string]string{"steady.dat": "unchanged", "inplace.dat": "modified",
				"grown.dat": "modified", "gone.dat": "missing"}
			if got := dvcStatuses(t, src, url); !reflect.DeepEqual(got, want) {
				t.Errorf("after the changes: dvc status = %v, want %v", got, want)
			}
		})
	}
}
