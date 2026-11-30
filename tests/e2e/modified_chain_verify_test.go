//go:build e2e

// End-to-end regression for #1033: verify --deep reported CORRUPTED on a
// healthy sync chain once a file had been modified.
//
// The base version's chunk is retained (it still holds the unchanged file), and
// it still holds the old copy of the modified file too. Deep verify matched tar
// members against the merged chain's files by path alone, so that old copy was
// checked against the new version's entry and failed, while restore --all,
// which reads each file from the object its entry names, was byte-identical.
package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// patterned returns n bytes after a fixed, non-magic prefix.
func patterned(prefix string, n int) []byte {
	data := []byte(prefix)
	for len(data) < n {
		data = append(data, byte(len(data)%251))
	}
	return data
}

// TestModifiedChain_DeepVerifyPasses is the #1033 regression.
func TestModifiedChain_DeepVerifyPasses(t *testing.T) {
	const bucket, prefix = "modified-chain-verify", "modified"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src := t.TempDir()
	files := make(map[string][]byte)
	write := func(name string, data []byte) {
		p := filepath.Join(src, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatalf("write source: %v", err)
		}
		files[name] = data
	}
	// Average >= 5 MB, so the base sync is chunked.
	for i, name := range []string{"modified-kept.bin", "modified-changed.bin"} {
		write(name, patterned(fmt.Sprintf("cargoship-modified-chain-%d-", i), 6*1024*1024))
	}
	dest := "s3://" + bucket + "/" + prefix
	out := runCargoship(t, "sync", src, dest, "--region", "us-east-1")
	m := syncUploadID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no upload ID in the first sync's output:\n%s", out)
	}
	baseID := m[1]

	// Change one file's content and size, and move its mtime on so the change
	// is seen whatever the filesystem's timestamp granularity.
	write("modified-changed.bin", patterned("cargoship-modified-chain-v2-", 6*1024*1024+4096))
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(src, "modified-changed.bin"), later, later); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	out = runCargoship(t, "sync", src, dest, "--region", "us-east-1")
	if m = syncUploadID.FindStringSubmatch(out); m == nil {
		t.Fatalf("no upload ID in the second sync's output:\n%s", out)
	}
	headID := m[1]

	// The test only proves something if the base chunk is retained and still
	// holds the superseded copy, so check the chain's shape.
	base := readUploadManifest(t, bucket, prefix, baseID)
	head := readUploadManifest(t, bucket, prefix, headID)
	if len(base.Chunks) == 0 {
		t.Fatalf("the base version %s has no chunks; the test needs a chunked base", baseID)
	}
	if head.PreviousManifestID != baseID {
		t.Fatalf("the head chains to %q, want the base %s", head.PreviousManifestID, baseID)
	}
	if len(head.Files) != 1 || filepath.Base(head.Files[0].Path) != "modified-changed.bin" {
		t.Fatalf("the head %s should store only the modified file, has %+v", headID, head.Files)
	}

	headURL := dest + "/uploads/" + headID
	assertRestoredAll(t, headURL, files)

	if out, err := runCargoshipAllowErr(t, "verify", headURL, "--deep", "--region", "us-east-1"); err != nil {
		t.Errorf("verify --deep of a healthy chain with a modified file failed: %v\n%s", err, out)
	}
}
