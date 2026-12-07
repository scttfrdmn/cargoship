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

// TestCrossVersionChain_OldRootPlusNewDeltaRestores pins #971. A version chain
// whose root was written by v0.16–v0.23 could not be restored once this build
// appended a version: the merged view carried the newest manifest's format
// version, so the old chunk's pre-#445 size estimate (12 MiB for a 1.8 KB
// object) was trusted as a lower bound and the object rejected as truncated.
//
// The root is the v0.16.1 chunked fixture, written by the released binary. The
// delta is written by the current build with `upload --incremental`.
func TestCrossVersionChain_OldRootPlusNewDeltaRestores(t *testing.T) {
	dir := filepath.Join(archivesDir, "v0.16.1", "chunked")
	fm := loadFixtureManifest(t, dir)
	// A bucket of its own: TestCrossVersionArchiveReadability replays this
	// fixture under the bucket its manifest records, and restore reads from the
	// bucket in the URL (#1032), so the copy needn't share it.
	bucket := "chain-v0-16-1-root"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	restoreObjectTree(t, bucket, dir)

	// 6 MiB, like the fixture's files, so the delta is chunked too. A small file
	// would go to direct mode, and restore does not yet handle a chain that mixes
	// the two layouts.
	newSrc := t.TempDir()
	newBody := strings.Repeat("cargoship-test: added by the current build on top of a v0.16.1 root\n", 6<<20/68)
	writeFile(t, filepath.Join(newSrc, "added.txt"), newBody)
	prev := filepath.Join(dir, "objects", filepath.FromSlash(fm.ManifestKey))
	// #1713: newSrc isn't the directory the fixture was uploaded from, which
	// the upload refuses without --allow-mixed-roots (see the restore below).
	out := runCargoship(t, "upload", newSrc, fmt.Sprintf("s3://%s/%s", bucket, fm.Prefix),
		"--incremental", "--prev-manifest", prev, "--allow-mixed-roots", "--region", "us-east-1")
	deltaID := extractUploadID(t, out)
	if deltaID == fm.UploadID {
		t.Fatalf("the delta reused the root's upload ID %s", deltaID)
	}

	headURL := fmt.Sprintf("s3://%s/%s/uploads/%s", bucket, fm.Prefix, deltaID)
	restoreDir := t.TempDir()
	// #1713: the root was uploaded from the directory the fixture was made
	// in, and the delta from newSrc, so the chain records two source roots and
	// restore refuses it without --allow-mixed-roots (the root's files are
	// written under their whole path, which findFileByBase finds). This test
	// is about the format versions, not the layout.
	args := []string{"restore", headURL, restoreDir, "--region", "us-east-1", "--allow-mixed-roots",
		"--file", filepath.Join(newSrc, "added.txt")}
	for _, f := range fm.Files {
		args = append(args, "--file", f.ManifestPath)
	}
	out, err := runCargoshipAllowErr(t, args...)
	if err != nil {
		t.Fatalf("restoring an old root plus a new delta failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "records 2 source roots") {
		t.Errorf("restore didn't say the chain records two source roots:\n%s", out)
	}

	for _, f := range fm.Files {
		got, err := os.ReadFile(findFileByBase(t, restoreDir, f.Base))
		if err != nil {
			t.Fatalf("%s: not restored: %v", f.Base, err)
		}
		sum := sha256.Sum256(got)
		if hex.EncodeToString(sum[:]) != f.SHA256 {
			t.Errorf("%s: restored bytes differ from what v0.16.1 stored", f.Base)
		}
	}
	got, err := os.ReadFile(findFileByBase(t, restoreDir, "added.txt"))
	if err != nil {
		t.Fatalf("added.txt: not restored: %v", err)
	}
	if string(got) != newBody {
		t.Errorf("added.txt: restored %d bytes that differ from the %d written", len(got), len(newBody))
	}
}
