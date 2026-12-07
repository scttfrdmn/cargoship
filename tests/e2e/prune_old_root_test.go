//go:build e2e

package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPrune_CompactsAnOldRootChainRestorably is the compaction half of #971.
// A chunk written before format 2.1 records the pre-#445 size estimate (12 MiB
// for a 1.8 KB object), which only its writer's version marks as untrusted.
// prune compacts the HEAD by writing the merged chain as a new manifest in this
// build's format, so the old chunk's estimate was recorded under a version
// restore trusts, and restore rejected the object as truncated.
func TestPrune_CompactsAnOldRootChainRestorably(t *testing.T) {
	dir := filepath.Join(archivesDir, "v0.16.1", "chunked")
	fm := loadFixtureManifest(t, dir)
	bucket := "prune-v0-16-1-root"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	restoreObjectTree(t, bucket, dir)

	// 6 MiB, so the delta is chunked like the root (prune refuses a mixed chain).
	newSrc := t.TempDir()
	newBody := strings.Repeat("cargoship-test: added on top of a v0.16.1 root, then pruned\n", 6<<20/60)
	writeFile(t, filepath.Join(newSrc, "added.txt"), newBody)
	prev := filepath.Join(dir, "objects", filepath.FromSlash(fm.ManifestKey))
	// #1713: newSrc isn't the directory the fixture was uploaded from, which
	// the upload refuses without --allow-mixed-roots (see the prune below).
	out := runCargoship(t, "upload", newSrc, fmt.Sprintf("s3://%s/%s", bucket, fm.Prefix),
		"--incremental", "--prev-manifest", prev, "--allow-mixed-roots", "--region", "us-east-1")
	deltaID := extractUploadID(t, out)

	// #1713: the root was uploaded from the directory the fixture was made
	// in, and the delta from newSrc, so the chain records two source roots:
	// prune compacts it, and restore reads the compacted HEAD, only with
	// --allow-mixed-roots (the root's files are written under their whole
	// path, which findFileByBase finds). This test is about the format
	// versions, not the layout.
	runCargoship(t, "dataset", "prune", fmt.Sprintf("s3://%s/%s", bucket, fm.Prefix),
		"--dataset-id", fm.UploadID, "--keep-last", "1", "--force", "--allow-mixed-roots", "--region", "us-east-1")

	restoreDir := t.TempDir()
	headURL := fmt.Sprintf("s3://%s/%s/uploads/%s", bucket, fm.Prefix, deltaID)
	if out, err := runCargoshipAllowErr(t, "restore", headURL, restoreDir, "--all", "--allow-mixed-roots",
		"--region", "us-east-1"); err != nil {
		t.Fatalf("restoring the compacted HEAD of an old-root chain failed: %v\n%s", err, out)
	}
	for _, f := range fm.Files {
		got, err := os.ReadFile(findFileByBase(t, restoreDir, f.Base))
		if err != nil {
			t.Fatalf("%s: not restored: %v", f.Base, err)
		}
		if sum := sha256.Sum256(got); hex.EncodeToString(sum[:]) != f.SHA256 {
			t.Errorf("%s: restored bytes differ from what v0.16.1 stored", f.Base)
		}
	}
	if got, err := os.ReadFile(findFileByBase(t, restoreDir, "added.txt")); err != nil || string(got) != newBody {
		t.Errorf("added.txt: restored %d bytes (%v), want the %d written", len(got), err, len(newBody))
	}
}
