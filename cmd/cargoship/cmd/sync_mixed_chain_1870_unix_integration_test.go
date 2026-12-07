//go:build integration && unix

package cmd

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// filesBLink1870 are directory B's files for #1870's test of a directory
// that is now a link (#1864): d holds two of them.
var filesBLink1870 = map[string]string{"a.txt": "cargoship-test 1870 a, of B\n", "z.txt": "cargoship-test 1870 z, of B\n",
	"d/x.txt": "cargoship-test 1870 d/x, of B\n", "d/y.txt": "cargoship-test 1870 d/y, of B\n"}

// TestSync_AFullVersionInPlaceOfAChainOfTwoRootsLeavesOutALinkedDirectory
// pins how #1870's full version meets #1864's kept paths. A directory of B
// that is now a symbolic link isn't walked, and a version built on the
// previous one lets that version's copies of the files under it stand. The
// full version a sync uploads in place of a chain of two roots builds on no
// version, so it keeps no copies: the scan's warnings come from its delta,
// after the full-version decision. Before, sync said the previous version's
// copies of the 2 files under d stood, then uploaded a full version without
// them. What the sync says now agrees with what a restore of it gives.
func TestSync_AFullVersionInPlaceOfAChainOfTwoRootsLeavesOutALinkedDirectory(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "sync-mixed-chain-1870-link"
	a, b, m1, m2 := mixedChainOf1870(t, e, prefix, filesA1870, filesBLink1870)
	dirInPlace1864(t, b, "d")
	touchFile(t, b, "a.txt", "cargoship-test 1870 a, v3\n", time.Now().Add(-time.Hour))

	out, err := runOut(t, NewSyncCmd(), b, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--ignore-budget")
	require.NoError(t, err, "2 of B's 4 files, at the cap: %s", out)
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	assertFullVersionOf1870(t, a, b, m1, m2, vs[2], out)
	assert.NotContains(t, out, "copies of the 2 files under it stand", "the full version keeps no copies: %s", out)
	assert.Contains(t, out, `Skipping "`+filepath.Join(b, "d")+`"`, "the link is named as the full version takes it")
	assert.Contains(t, out, "It leaves out 2 of the dataset's files under "+filepath.ToSlash(b))
	assert.Contains(t, out, filepath.ToSlash(filepath.Join(b, "d", "x.txt")))
	assert.Equal(t, map[string]string{"a.txt": "cargoship-test 1870 a, v3\n", "z.txt": filesBLink1870["z.txt"]},
		restoredTree(t, e, prefix, vs[2].UploadID), "the newest version holds what the sync said")
}

// TestRunOneSync_AFullVersionInPlaceOfAChainOfTwoRootsLeavesOutALinkedDirectory
// is the same for a `ghostship run` cycle: its heartbeat names the kept
// paths of the final delta (notRegularWarning), so it says no copies stand.
func TestRunOneSync_AFullVersionInPlaceOfAChainOfTwoRootsLeavesOutALinkedDirectory(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "writers/w1"
	a, b, m1, m2 := mixedChainOf1870(t, e, prefix, filesA1870, filesBLink1870)
	p := fleetCycleParams(t, e, b, e.s3)
	p.manifestCache = nil // the version is read from S3, as stored
	dirInPlace1864(t, b, "d")
	touchFile(t, b, "a.txt", "cargoship-test 1870 a, v3\n", time.Now().Add(-time.Hour))

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	m3, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, res.Result.UploadID)
	require.NoError(t, err)
	assertFullVersionOf1870(t, a, b, m1, m2, m3, res.ParentWarning)
	assert.NotContains(t, res.ParentWarning, "stored copies stand", "the full version keeps no copies")
	assert.Contains(t, res.ParentWarning, "It leaves out 2 of the dataset's files under "+filepath.ToSlash(b))
	assert.Equal(t, map[string]string{"a.txt": "cargoship-test 1870 a, v3\n", "z.txt": filesBLink1870["z.txt"]},
		restoredTree(t, e, prefix, m3.UploadID), "the newest version holds what the heartbeat said")
}
