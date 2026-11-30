//go:build e2e

package e2e

import (
	"strings"
	"testing"
)

// TestLegacySlashedPrefix_DeleteRemovesEveryObject is the #1117 regression. A
// pre-#1012 sync to "s3://b/p/" stored the upload's chunks at "p//uploads/<id>/".
// Restore reads them there since #1113, but delete resolved chunk keys to the
// normalized "p/uploads/<id>/…" only, reported them deleted, and left every
// chunk behind: unreferenced objects that keep billing.
func TestLegacySlashedPrefix_DeleteRemovesEveryObject(t *testing.T) {
	const bucket = "legacy-slashed-delete"
	uploadID, _ := legacySlashedArchive(t, bucket, "backups")
	legacy := "backups//uploads/" + uploadID + "/"
	if len(gcKeysUnder(t, bucket, legacy)) == 0 {
		t.Fatalf("setup: no objects under %s", legacy)
	}

	out, err := gcRun(t, "yes\n", "delete", "--bucket", bucket, "--prefix", "backups", "--upload-id", uploadID, "--region", "us-east-1")
	if err != nil {
		t.Fatalf("delete of a slashed-prefix upload failed: %v\n%s", err, out)
	}
	var chunks []string
	for _, k := range gcKeysUnder(t, bucket, legacy) {
		if strings.Contains(k, "/shard-") {
			chunks = append(chunks, k)
		}
	}
	if len(chunks) > 0 {
		t.Errorf("delete left %d chunk object(s) of the upload at the legacy location: %v\n%s", len(chunks), chunks, out)
	}
}
