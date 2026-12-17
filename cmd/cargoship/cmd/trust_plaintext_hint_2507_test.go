package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestTrustPlaintextHint_NamesABucketDefaultChange pins the #2507 review
// round 2's M2. A dataset synced without --kms-key-id stores its manifests
// under the bucket's default encryption. After that default changes, a sync
// that only deleted files writes a version that names no data, records no
// key, and is stored under the new default, so it isn't stored under the
// key of the data it is judged by (#2194), a compacted version's pruned
// objects among them (#2495). It is refused, and the way past named, but not
// that cause: only a CargoShip older than v0.44.0, or a manifest rewritten by
// hand.
func TestTrustPlaintextHint_NamesABucketDefaultChange(t *testing.T) {
	const cause = "a sync without --kms-key-id that only deleted files, run after the bucket's default encryption changed"
	for name, hint := range map[string]string{
		"restore, verify and sync": trustPlaintextHint,
		"a resume":                 incrementalWay{resumed: "u1", by: resumeByCommand}.trust(),
	} {
		assert.Contains(t, hint, cause, name)
		assert.Contains(t, hint, "--trust-plaintext-manifest", name)
	}
	err := previousManifestReadError("b", "p", &manifest.UnauthenticatedManifestError{UploadID: "u1"})
	assert.Contains(t, err.Error(), cause, "sync")
	assert.Contains(t, err.Error(), "rerun with --force", "sync")
}
