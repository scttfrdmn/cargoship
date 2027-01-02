//go:build integration

package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSync_ForceOnAnEmptiedSourceOfAnEmptyDatasetGoesAhead pins #1757's
// round-1 review, M22: the --force refusal of an emptied source (#1642) is
// only for a dataset that holds files. One whose files were all recorded
// deleted leaves nothing for the full version to keep.
func TestSync_ForceOnAnEmptiedSourceOfAnEmptyDatasetGoesAhead(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n"})
	const prefix = "force-empty-dataset"
	require.NoError(t, runSyncCmd(t, e, src, prefix))
	emptyDir(t, src)
	require.NoError(t, runSyncCmd(t, e, src, prefix, "--allow-empty-source", "--track-deletes", "--max-delete-percent", "100"))
	require.Len(t, deletionTestVersions(t, e, prefix), 2, "the delete is recorded")

	out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion,
		"--force", "--allow-empty-source", "--json")
	require.NoError(t, err, "the dataset holds no files, so there is nothing to keep:\n%s", out)
}
