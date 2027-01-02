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

// TestBalance_AParentThatIsntStoredIsRefused pins the #2641 review, round
// 10, 1: a version whose parent's manifest isn't stored is refused, exit 1,
// with "No flag gets past this ... sync --force", in a dry run and a repair
// alike. Until #3167 the parent was looked for where a release before
// v0.44.0 stored it too (/PREFIX/uploads/, #2486), and a read S3 failed
// there was the run's error; since #3167 its own key is the only place.
func TestBalance_AParentThatIsntStoredIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("balance2641places%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2641 a\n"})
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
	touchFile(t, src, "b.txt", "cargoship-test 2641 b\n", time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	parent, child := vs[0], vs[1]
	if child.PreviousManifestID != parent.UploadID {
		parent, child = child, parent
	}
	require.Equal(t, parent.UploadID, child.PreviousManifestID)
	e.deleteKeys(t, manifest.UploadKey(prefix, parent.UploadID, manifest.ManifestFileNameGZ))

	for _, args := range [][]string{{"--dry-run"}, {"--repair"}} {
		out, err := e.balance(t, prefix, child.UploadID, nil, args...)
		t.Logf("%v:\n%s\nerr: %v", args, out, err)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.Contains(t, out+err.Error(), "No flag gets past this", "%v: it is refused", args)
		assert.Contains(t, out, "would be REFUSED", "%v", args)
	}
}
