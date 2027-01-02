//go:build integration

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSync_ForceOnAnEmptiedSourceIsRefused pins #1642 item 1. `sync --force
// --allow-empty-source` of a source emptied since its dataset was backed up
// recorded nothing and reported "unchanged": a full version of nothing has no
// changes, so the dataset's newest version still held every file. It is
// refused, and the refusal names the sync that records the deletes.
func TestSync_ForceOnAnEmptiedSourceIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "sub/b.txt": "cargoship-test b\n"})
	const prefix = "force-empty-1642"
	require.NoError(t, runSyncCmd(t, e, src, prefix))
	require.Len(t, deletionTestVersions(t, e, prefix), 1)

	emptyDir(t, src)
	out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion,
		"--force", "--allow-empty-source", "--json")
	require.Error(t, err, "a full version of an emptied source must not report unchanged:\n%s", out)
	t.Log(err)
	assert.Contains(t, err.Error(), "--track-deletes", "the refusal names the sync that records the deletes")
	assert.Len(t, deletionTestVersions(t, e, prefix), 1, "nothing is recorded")
}
