package cmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestCompactionAdvice_3169StatesTheFailureAndAWayOn pins the #3169 review.
// A compaction another command's manifest replaced, or whose undo another
// command stopped, says to check the version with verify --deep. For a
// CORRUPTED file or a missing chunk it said to prune and delete nothing
// "until it is repaired", as a balance of v0.31.0 to v0.51.1 may have stored
// another version's bytes (#1930, #1940). Under the format floor (#3166) no
// such balance wrote a version this release reads, and no repair exists. So
// each says what the failure means, what not to run, and a way on.
func TestCompactionAdvice_3169StatesTheFailureAndAWayOn(t *testing.T) {
	const bucket, key = "bk", "p/uploads/u1/manifest.json.gz"
	bak := key + preCompactBackupSuffix
	sent := &manifest.SentObject{ETag: `"etag-1"`}
	cause := errors.New("cause")
	for _, tc := range []struct {
		name string
		msg  string
	}{
		{"a compaction another command's manifest replaced",
			compactionNotRestored("u1", bucket, key, bak, manifest.ErrManifestChanged).Error()},
		{"a compaction stored again that can't be told", compactionNotRestored("u1", bucket, key, bak, cause).Error()},
		{"an undo another command's manifest stopped",
			undoFailed("u1", "run-1", "u0", bucket, bak, sent, cause, cause, true).Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Contains(t, tc.msg, "If it reports a file CORRUPTED or a chunk missing, the version's data there "+
				"isn't what was stored")
			assert.Contains(t, tc.msg, "don't run `dataset prune` on the dataset or `delete` a version of it, which "+
				"may hold the good copy, until you know why")
			assert.Contains(t, tc.msg, "Then restore the files from a version `verify --deep` passes, or upload them "+
				"again from their source")
			for _, stale := range []string{"repaired", "v0.31.0", "v0.51.1", "before v0.52.0", "issues/1930",
				"issues/1940"} {
				assert.NotContains(t, tc.msg, stale)
			}
		})
	}
}
