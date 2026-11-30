//go:build e2e

// End-to-end regression for #987: an upload records each file's MD5
// (FileEntry.ContentHash, the hash DVC compares) in the same pass that takes
// its SHA-256, so the features that read it work: restore --hash, dvc export
// and upload --generate-dvc-files. Nothing wrote the field before, so on every
// upload restore --hash found no file, and both .dvc writers wrote nothing.
package e2e

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// md5Hex is the MD5 of b as DVC records it.
func md5Hex(b []byte) string {
	s := md5.Sum(b) //nolint:gosec // DVC's content hash, not a security use
	return hex.EncodeToString(s[:])
}

// contentHashTree writes three files under src, one in a subdirectory, and
// returns their contents by source-relative path. Each starts with a fixed
// text prefix, so no file opens with a magic number. big makes each 6 MiB,
// which defeats the direct-upload heuristic, so the upload is packed into
// chunks; patterned, so it compresses to little.
func contentHashTree(t *testing.T, src string, big bool) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	for i, rel := range []string{"hash-a.dat", "hash-b.dat", "sub/hash-c.dat"} {
		data := []byte(fmt.Sprintf("cargoship-content-hash-%d-", i))
		if big {
			for len(data) < 6*1024*1024 {
				data = append(data, byte((len(data)*(i+3))%251))
			}
		}
		p := filepath.Join(src, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
		files[rel] = data
	}
	return files
}

// assertDVCFiles checks that dir holds a .dvc file for every file, at its
// source-relative path, recording the file's MD5.
func assertDVCFiles(t *testing.T, what, dir string, files map[string][]byte) {
	t.Helper()
	for rel, data := range files {
		raw, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)+".dvc"))
		if err != nil {
			t.Errorf("%s wrote no .dvc file for %s: %v", what, rel, err)
			continue
		}
		if want := "md5: " + md5Hex(data); !strings.Contains(string(raw), want) {
			t.Errorf("%s: %s.dvc does not record %q:\n%s", what, rel, want, raw)
		}
	}
}

// TestContentHash_RestoreByHashAndDVCFiles uploads a tree both ways (direct
// objects and packed chunks), then restores one file by its MD5 and checks the
// .dvc files both writers produce.
func TestContentHash_RestoreByHashAndDVCFiles(t *testing.T) {
	for _, tc := range []struct {
		name string
		big  bool
	}{{"direct", false}, {"chunked", true}} {
		t.Run(tc.name, func(t *testing.T) {
			bucket := "content-hash-" + tc.name
			if err := createBucket(substrateURL, bucket); err != nil {
				t.Fatalf("create bucket: %v", err)
			}
			src := t.TempDir()
			files := contentHashTree(t, src, tc.big)
			dest := "s3://" + bucket + "/archives"
			generated := t.TempDir()
			out := runCargoship(t, "upload", src, dest, "--region", "us-east-1",
				"--generate-dvc-files", "--dvc-output-dir", generated)
			id := extractUploadID(t, out)
			url := dest + "/uploads/" + id

			m := readUploadManifest(t, bucket, "archives", id)
			if chunked := len(m.Chunks) > 0; chunked != tc.big {
				t.Fatalf("the upload took the wrong path: %d chunks, want chunked=%v", len(m.Chunks), tc.big)
			}
			if len(m.Files) != len(files) {
				t.Fatalf("manifest lists %d files, want %d", len(m.Files), len(files))
			}
			for _, f := range m.Files {
				rel := filepath.ToSlash(manifest.RelativeToSource(m.SourcePath, f.Path))
				if want := md5Hex(files[rel]); f.ContentHash != want {
					t.Errorf("%s: manifest content_hash = %q, want its MD5 %q", rel, f.ContentHash, want)
				}
			}

			exported := t.TempDir()
			runCargoship(t, "dvc", "export", url, exported, "--region", "us-east-1")
			assertDVCFiles(t, "dvc export", exported, files)
			assertDVCFiles(t, "upload --generate-dvc-files", generated, files)

			const target = "sub/hash-c.dat"
			restoreDir := t.TempDir()
			runCargoship(t, "restore", url, restoreDir, "--region", "us-east-1", "--hash", md5Hex(files[target]))
			got, err := os.ReadFile(findFileByBase(t, restoreDir, filepath.Base(target)))
			if err != nil {
				t.Fatalf("read restored file: %v", err)
			}
			if string(got) != string(files[target]) {
				t.Fatalf("restore --hash wrote %d bytes that differ from %s's %d", len(got), target, len(files[target]))
			}
		})
	}
}

// TestContentHash_SyncVersionRestoresByHash: a sync version records the MD5 of
// what it stores too, so a file a later version added restores by hash from
// that version.
func TestContentHash_SyncVersionRestoresByHash(t *testing.T) {
	src, head := syncTwice(t, "content-hash-sync")
	data, err := os.ReadFile(filepath.Join(src, "delta.txt"))
	if err != nil {
		t.Fatalf("read source: %v", err)
	}
	restoreDir := t.TempDir()
	runCargoship(t, "restore", head, restoreDir, "--region", "us-east-1", "--hash", md5Hex(data))
	got, err := os.ReadFile(findFileByBase(t, restoreDir, "delta.txt"))
	if err != nil {
		t.Fatalf("read restored file: %v", err)
	}
	if string(got) != string(data) {
		t.Fatalf("restore --hash wrote %q, want %q", got, data)
	}
}
