//go:build e2e

package e2e

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestCrossVersionChain_AnOldRootIsRefusedAsAParent pins the format floor
// (#3166) on a chain. A version this build would add to a root that a
// release before v0.58.0 wrote is refused with the one message, and nothing
// is stored: by `upload --incremental` given the root's manifest, and by a
// sync to the destination, which finds it there. #971's chain of an old root
// and a new delta, whose restore and compaction this test and
// TestPrune_RefusesAnOldRoot covered, can't be made any more.
func TestCrossVersionChain_AnOldRootIsRefusedAsAParent(t *testing.T) {
	dir := filepath.Join(archivesDir, "v0.16.1", "chunked")
	fm := loadFixtureManifest(t, dir)
	// A bucket of its own: TestCrossVersionArchivesAreRefused replays this
	// fixture under the bucket its manifest records.
	bucket := "chain-v0-16-1-root"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	restoreObjectTree(t, bucket, dir)
	stored := listKeys(t, bucket, "")

	src := t.TempDir()
	writeFile(t, filepath.Join(src, "added.txt"), "cargoship-test: added by the current build on top of a v0.16.1 root\n")
	dest := fmt.Sprintf("s3://%s/%s", bucket, fm.Prefix)
	prev := filepath.Join(dir, "objects", filepath.FromSlash(fm.ManifestKey))
	for name, args := range map[string][]string{
		"upload given the root's manifest": {"upload", src, dest, "--incremental", "--prev-manifest", prev,
			"--allow-mixed-roots", "--region", "us-east-1"},
		"sync": {"sync", src, dest, "--region", "us-east-1"},
	} {
		t.Run(name, func(t *testing.T) {
			runRefused(t, args...)
			if after := listKeys(t, bucket, ""); strings.Join(after, "\n") != strings.Join(stored, "\n") {
				t.Errorf("the refused %s changed the bucket:\nbefore %q\nafter  %q", args[0], stored, after)
			}
		})
	}
}
