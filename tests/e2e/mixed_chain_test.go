//go:build e2e

// End-to-end regression for #1106: a version chain that mixes a chunked upload
// and a direct one could not restore its direct files.
//
// It was an ordinary sync pattern before v0.52.0 (#1798): a large first sync
// was packed into chunks, and a later delta of a few small files took the
// direct fast path. Restore
// decided "direct or chunked" once for the whole merged manifest, from whether
// it had any chunks, so the delta's direct objects were opened as tar chunks
// and failed with "tar read: invalid input: magic number mismatch".
package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// readUploadManifest fetches and parses the plaintext manifest of uploadID
// under bucket/prefix.
func readUploadManifest(t *testing.T, bucket, prefix, uploadID string) *manifest.Manifest {
	t.Helper()
	key := prefix + "/uploads/" + uploadID + "/" + manifest.ManifestFileNameGZ
	out, err := fixtureS3Client().GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	m, err := manifest.FromJSONCompressed(readAllAndClose(t, out))
	if err != nil {
		t.Fatalf("parse %s: %v", key, err)
	}
	return m
}

// mixedChain syncs a chunked base (two 6 MiB files) to bucket/prefix, and then
// uploads a direct delta (one small new file) to it with upload --incremental. It returns the delta's URL, the
// dataset ID, and every file of the dataset by name.
func mixedChain(t *testing.T, bucket, prefix string) (headURL, datasetID string, files map[string][]byte) {
	t.Helper()
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	src := t.TempDir()
	files = make(map[string][]byte)
	write := func(name string, data []byte) {
		if err := os.WriteFile(filepath.Join(src, name), data, 0o644); err != nil {
			t.Fatalf("write source: %v", err)
		}
		files[name] = data
	}
	// Average >= 5 MB, so the first sync is chunked. Patterned after a fixed
	// prefix: it compresses well and no file starts with a magic number.
	for i, name := range []string{"mixed-base-a.bin", "mixed-base-b.bin"} {
		data := []byte(fmt.Sprintf("cargoship-mixed-chain-%d-", i))
		for len(data) < 6*1024*1024 {
			data = append(data, byte(len(data)%251))
		}
		write(name, data)
	}
	dest := "s3://" + bucket + "/" + prefix
	out := runCargoship(t, "sync", src, dest, "--region", "us-east-1")
	m := syncUploadID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no upload ID in the first sync's output:\n%s", out)
	}
	baseID := m[1]

	// #1798: since v0.52.0 a sync incremental keeps its dataset's mode, so a
	// second sync's delta would be chunked like the base. Mixed chains that
	// releases before it wrote are still read, and upload --incremental
	// --direct-upload still writes one.
	write("mixed-delta.txt", []byte("cargoship-mixed-chain-delta: a small file the delta stores directly\n"))
	key := prefix + "/uploads/" + baseID + "/" + manifest.ManifestFileNameGZ
	got, err := fixtureS3Client().GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	prev := filepath.Join(t.TempDir(), manifest.ManifestFileNameGZ)
	if err := os.WriteFile(prev, readAllAndClose(t, got), 0o600); err != nil {
		t.Fatalf("write the base manifest: %v", err)
	}
	out = runCargoship(t, "upload", src, dest, "--incremental", "--prev-manifest", prev, "--direct-upload",
		"--region", "us-east-1")
	headID := extractUploadID(t, out)
	if headID == baseID {
		t.Fatalf("the delta reused the base's upload ID %s:\n%s", baseID, out)
	}

	// The test only proves something if the chain really is mixed.
	base := readUploadManifest(t, bucket, prefix, baseID)
	head := readUploadManifest(t, bucket, prefix, headID)
	if len(base.Chunks) == 0 {
		t.Fatalf("the base version %s has no chunks; the test needs a chunked base", baseID)
	}
	if len(head.Chunks) != 0 || len(head.Files) == 0 {
		t.Fatalf("the delta %s has %d chunks and %d files; the test needs a direct delta", headID, len(head.Chunks), len(head.Files))
	}
	if head.PreviousManifestID != baseID {
		t.Fatalf("the delta chains to %q, want the base %s", head.PreviousManifestID, baseID)
	}
	datasetID = head.DatasetID
	if datasetID == "" {
		datasetID = baseID
	}
	return dest + "/uploads/" + headID, datasetID, files
}

// assertRestoredAll restores every file of url with restore --all and checks
// each one byte for byte.
func assertRestoredAll(t *testing.T, url string, files map[string][]byte) {
	t.Helper()
	dir := t.TempDir()
	out, err := runCargoshipAllowErr(t, "restore", url, dir, "--all", "--region", "us-east-1")
	if err != nil {
		t.Errorf("restore --all of a mixed chunked/direct chain failed: %v\n%s", err, out)
		return
	}
	for name, want := range files {
		p := findFileByBaseOrEmpty(dir, name)
		if p == "" {
			t.Errorf("restore --all wrote no %s:\n%s", name, out)
			continue
		}
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read restored %s: %v", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("restored %s differs from the source (%d bytes vs %d)", name, len(got), len(want))
		}
	}
}

// TestMixedChain_RestoresAndDeepVerifies is the #1106 regression.
func TestMixedChain_RestoresAndDeepVerifies(t *testing.T) {
	head, _, files := mixedChain(t, "mixed-chain-restore", "mixed")

	assertRestoredAll(t, head, files)

	if out, err := runCargoshipAllowErr(t, "verify", head, "--deep", "--region", "us-east-1"); err != nil {
		t.Errorf("verify --deep of a mixed chunked/direct chain failed: %v\n%s", err, out)
	}

	// download reads through the same extractor.
	dir := t.TempDir()
	out, err := runCargoshipAllowErr(t, "download", head, dir, "--region", "us-east-1")
	if err != nil {
		t.Errorf("download of a mixed chunked/direct chain failed: %v\n%s", err, out)
	} else {
		for name := range files {
			if findFileByBaseOrEmpty(dir, name) == "" {
				t.Errorf("download wrote no %s:\n%s", name, out)
			}
		}
	}

	// The dry run lists every file it would fetch, the direct one included.
	out, err = runCargoshipAllowErr(t, "download", head, "--dry-run", "--region", "us-east-1")
	if err != nil {
		t.Fatalf("download --dry-run failed: %v\n%s", err, out)
	}
	for name := range files {
		if !strings.Contains(out, name) {
			t.Errorf("download --dry-run doesn't list %s:\n%s", name, out)
		}
	}
}

// TestMixedChain_PruneLeavesItRestorable: whatever dataset prune does with a
// mixed chain (today it refuses), the newest version must still restore in full
// afterwards.
func TestMixedChain_PruneLeavesItRestorable(t *testing.T) {
	head, datasetID, files := mixedChain(t, "mixed-chain-prune", "mixed")
	out, err := runCargoshipAllowErr(t, "dataset", "prune", "s3://mixed-chain-prune/mixed",
		"--dataset-id", datasetID, "--keep-last", "1", "--force", "--region", "us-east-1")
	t.Logf("dataset prune (err=%v):\n%s", err, out)
	assertRestoredAll(t, head, files)
}
