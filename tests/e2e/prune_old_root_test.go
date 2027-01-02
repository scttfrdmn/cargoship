//go:build e2e

package e2e

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestPrune_RefusesAnOldRoot pins the format floor (#3166) on compaction.
// prune of a dataset whose root a release before v0.58.0 wrote is refused
// with the one message, and the bucket is left as it was: it would write the
// chain as a new manifest in this build's format, and this build reads
// nothing such a release wrote. It replaces #971's compaction of an old-root
// chain, which can't be made any more (TestCrossVersionChain_AnOldRootIsRefusedAsAParent).
func TestPrune_RefusesAnOldRoot(t *testing.T) {
	dir := filepath.Join(archivesDir, "v0.16.1", "chunked")
	fm := loadFixtureManifest(t, dir)
	bucket := "prune-v0-16-1-root"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	restoreObjectTree(t, bucket, dir)
	stored := listKeys(t, bucket, "")

	runRefused(t, "dataset", "prune", fmt.Sprintf("s3://%s/%s", bucket, fm.Prefix),
		"--dataset-id", fm.UploadID, "--keep-last", "1", "--force", "--region", "us-east-1")
	if after := listKeys(t, bucket, ""); strings.Join(after, "\n") != strings.Join(stored, "\n") {
		t.Errorf("the refused prune changed the bucket:\nbefore %q\nafter  %q", stored, after)
	}
}
