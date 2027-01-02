//go:build integration

package cmd

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_SaysOnStderrWhenAVersionNamesAnotherUploadsObjects pins #2795
// for prune: a pruned version whose manifest names another upload's
// objects has them kept, and the prune exits 0, as #2773 made it. The only
// sign was the Not deleted listing on stdout, which a scheduled prune
// --force that checks its exit code, and mails its stderr, never sees. It
// is said on stderr too now, as a warning, in a dry run and a prune alike,
// and the exit stays 0. #3168: the version names an object in the other
// upload's root at a direct file's key, the one form a manifest records one
// in; a key of another form is refused as it is read.
func TestPrune_SaysOnStderrWhenAVersionNamesAnotherUploadsObjects(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("prune-kept-2795-%d", time.Now().UnixNano())
	v1, v2 := e.datasetOf2662(t, prefix)
	other := e.otherUpload2662(t, prefix)
	target := manifest.UploadKey(prefix, other.UploadID, "files/extra.txt")
	e.putObject(t, target, "cargoship-test 2795 in another upload's root\n")
	e.plantKey2662(t, prefix, v1, target)

	for _, args := range [][]string{{"--dry-run"}, nil} {
		stdout, stderr, err := e.pruneSplit(t, prefix, v2.DatasetID, 1, args...)
		t.Logf("%v stdout:\n%s\nstderr:\n%s", args, stdout, stderr)
		require.NoError(t, err, "%v: the exit stays 0", args)
		assert.Contains(t, stdout, "Not deleted: 1 object(s)", "%v", args)
		assert.Contains(t, stderr, "Warning: dataset prune: 1 object(s) the pruned versions' manifests name", "%v",
			args)
		assert.Contains(t, stderr, "may have been planted by anyone who may write under the prefix", "%v", args)
		assert.Contains(t, stderr, "s3://"+e.bucket+"/"+target, "%v: it names the first", args)
	}
}
