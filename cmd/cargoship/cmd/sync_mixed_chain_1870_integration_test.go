//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	versionpkg "github.com/scttfrdmn/cargoship/internal/version"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// files1870 are the files of #1870's directory B. Directory A holds the same
// paths with other bytes, so the version of B built on the version of A
// stores both, and holds every file of B.
var files1870 = map[string]string{"x.txt": "cargoship-test 1870 x, of B\n", "y.txt": "cargoship-test 1870 y, of B\n"}

// mixedChain1870 stores, under prefix, #1870's chain of two source roots:
// v1, an upload of directory A, and v2, an `upload --incremental
// --prev-manifest v1 --allow-mixed-roots` of directory B, as a writer before
// v0.52.0 wrote without the flag (#1713). It returns the two roots, each with
// its links resolved, as the upload records it, and the two versions.
func mixedChain1870(t *testing.T, e *uploadEmulator, prefix string) (a, b string, m1, m2 *manifest.Manifest) {
	t.Helper()
	var err error
	a, err = filepath.EvalSymlinks(writeSourceTree(t, map[string]string{"x.txt": "cargoship-test 1870 x, of A, v1\n",
		"y.txt": "cargoship-test 1870 y, of A, v1\n"}))
	require.NoError(t, err)
	b, err = filepath.EvalSymlinks(writeSourceTree(t, files1870))
	require.NoError(t, err)
	out, err := e.upload(t, a, prefix)
	require.NoError(t, err, out)
	v1 := e.newUploadID(t, prefix)
	out, err = e.upload(t, b, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1),
		"--allow-mixed-roots")
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, prefix, v1)
	ctx := context.Background()
	m1, err = manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	m2, err = manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v2)
	require.NoError(t, err)
	require.Equal(t, v1, m2.PreviousManifestID)
	require.Len(t, manifest.MixedSourceRoots([]*manifest.Manifest{m2, m1}), 2, "the chain records two roots")
	require.Len(t, m2.Files, len(files1870), "v2 holds every file of B")
	return a, b, m1, m2
}

// assertFullVersionOf1870 checks that m3, the version a sync of b wrote on
// #1870's chain (m1, m2), is a full version that continues the dataset, and
// that warning, what the sync said, names why: the two roots the chain
// records, and the version it didn't build on.
func assertFullVersionOf1870(t *testing.T, a, b string, m1, m2, m3 *manifest.Manifest, warning string) {
	t.Helper()
	assert.Equal(t, manifest.SyncTypeFull, m3.SyncType, "a version built on a chain of two roots doesn't restore")
	assert.Empty(t, m3.PreviousManifestID)
	assert.Equal(t, m1.DatasetID, m3.DatasetID, "the version stays in the dataset")
	assert.Equal(t, 3, m3.VersionOrdinal)
	assert.Equal(t, filepath.ToSlash(b), m3.SourcePath)
	assert.Contains(t, warning, m2.UploadID, "the warning names the version it doesn't build on")
	assert.Contains(t, warning, filepath.ToSlash(a), "and each root the chain records")
	assert.Contains(t, warning, filepath.ToSlash(b))
	assert.Contains(t, warning, m1.UploadID)
	assert.Contains(t, warning, "full version")
	assert.NotContains(t, warning, "and this cycle records", "the version it would build on records this root")
}

// TestSync_AChainOfTwoRootsGetsAFullVersion pins #1870 for `cargoship sync`.
// A sync of B on a chain whose older version is of A wrote the next version
// on it, exited 0 and said nothing, and a restore of that version refused it:
// its chain records two roots. A sync with a change now uploads a full
// version of the dataset, which restores, and says why. One with no changes
// writes nothing.
func TestSync_AChainOfTwoRootsGetsAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "sync-mixed-chain-1870"
	a, b, m1, m2 := mixedChain1870(t, e, prefix)
	dest := "s3://" + e.bucket + "/" + prefix

	out, err := runOut(t, NewSyncCmd(), b, dest, "--region", testRegion, "--ignore-budget")
	require.NoError(t, err, out)
	assert.Len(t, deletionTestVersions(t, e, prefix), 2, "a sync with no changes writes nothing: %s", out)
	assert.NotContains(t, out, "full version", "a sync with no changes writes nothing, so it has nothing to say")

	touchFile(t, b, "y.txt", "cargoship-test 1870 y, v3\n", time.Now().Add(-time.Hour))
	out, err = runOut(t, NewSyncCmd(), b, dest, "--region", testRegion, "--ignore-budget", "--dry-run")
	require.NoError(t, err, out)
	assert.Len(t, deletionTestVersions(t, e, prefix), 2, "a dry run writes nothing")
	assert.Contains(t, out, "would upload every file again as a full version", "a dry run says what the sync would do")

	out, err = runOut(t, NewSyncCmd(), b, dest, "--region", testRegion, "--ignore-budget")
	require.NoError(t, err, out)
	t.Log(out)
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	m3 := vs[2]
	assertFullVersionOf1870(t, a, b, m1, m2, m3, out)

	want := map[string]string{"x.txt": files1870["x.txt"], "y.txt": "cargoship-test 1870 y, v3\n"}
	assert.Equal(t, want, restoredTree(t, e, prefix, m3.UploadID), "the newest version restores")

	// The next sync builds on the full version: its chain records one root.
	touchFile(t, b, "x.txt", "cargoship-test 1870 x, v4\n", time.Now().Add(-time.Hour))
	out, err = runOut(t, NewSyncCmd(), b, dest, "--region", testRegion, "--ignore-budget")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "full version")
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 4)
	m4, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, vs[3].UploadID)
	require.NoError(t, err)
	assert.Equal(t, manifest.SyncTypeIncremental, m4.SyncType)
	assert.Equal(t, m3.UploadID, m4.PreviousManifestID)
	want["x.txt"] = "cargoship-test 1870 x, v4\n"
	assert.Equal(t, want, restoredTree(t, e, prefix, m4.UploadID))
}

// TestRunOneSync_AChainOfTwoRootsGetsAFullVersion pins #1870 for a
// `ghostship run` cycle. otherRoot compared only the version a cycle builds
// on with the cycle's root. When that version records the cycle's root but
// an older one another, the cycle wrote the next version on the chain, and
// the heartbeat said nothing; a restore of that version refused it. A cycle
// with a change now uploads a full version of the dataset, which restores,
// and the heartbeat says why. So does one of a write-only writer, which
// diffs against its manifest cache: the cached dataset holds the files of
// the other root, outside its own (OutsideSourceRoot).
func TestRunOneSync_AChainOfTwoRootsGetsAFullVersion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cached bool
	}{
		{name: "a writer that reads its manifests"},
		{name: "a write-only writer, on its manifest cache", cached: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			const prefix = "writers/w1"
			a, b, m1, m2 := mixedChain1870(t, e, prefix)
			client := e.s3
			if tc.cached {
				client = fleetRoleS3(e.s3, prefix, nil)
			}
			p := fleetCycleParams(t, e, b, client)
			require.Equal(t, prefix, p.prefix)
			if tc.cached {
				// The entry the writer's last cycle saved: the dataset as of v2.
				require.NoError(t, p.manifestCache.Save(cacheKeyFor(p), mergedDataset([]*manifest.Manifest{m2, m1}),
					versionpkg.Version))
			} else {
				p.manifestCache = nil // the version is read from S3, as stored
			}

			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			require.True(t, res.NoChanges, "nothing changed: %+v", res.Delta)
			assert.Empty(t, res.ParentWarning, "a cycle with no changes writes nothing, so it has nothing to say")
			if tc.cached {
				require.Equal(t, deltaSourceCache, res.DeltaSource)
			} else {
				require.Equal(t, deltaSourceS3, res.DeltaSource)
			}

			touchFile(t, b, "y.txt", "cargoship-test 1870 y, v3\n", time.Now().Add(-time.Hour))
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			t.Log(res.ParentWarning)
			m3, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, res.Result.UploadID)
			require.NoError(t, err)
			if tc.cached {
				// The cache holds the merged dataset, not the chain, so the
				// warning names the root it records and a file outside it.
				assert.Equal(t, manifest.SyncTypeFull, m3.SyncType, "a version built on a chain of two roots doesn't restore")
				assert.Empty(t, m3.PreviousManifestID)
				assert.Equal(t, m1.DatasetID, m3.DatasetID, "the version stays in the dataset")
				assert.Equal(t, 3, m3.VersionOrdinal)
				assert.Contains(t, res.ParentWarning, m2.UploadID)
				assert.Contains(t, res.ParentWarning, filepath.ToSlash(b))
				assert.Contains(t, res.ParentWarning, filepath.ToSlash(a), "it names a file outside the root")
				assert.Contains(t, res.ParentWarning, "full version")
			} else {
				assertFullVersionOf1870(t, a, b, m1, m2, m3, res.ParentWarning)
			}

			want := map[string]string{"x.txt": files1870["x.txt"], "y.txt": "cargoship-test 1870 y, v3\n"}
			assert.Equal(t, want, restoredTree(t, e, p.prefix, m3.UploadID), "the newest version restores")
		})
	}
}

// TestSync_AFullVersionInPlaceOfAChainOfTwoRootsIsGuarded pins #1870: the
// full version a sync uploads in place of one built on a chain of two roots
// leaves out every file of the dataset the scan doesn't find, so it is
// checked as a --force version is (#1639). A source that lost files, as a
// partial mount does, is refused over the cap. So is an empty source whose
// deletions --allow-empty-source --track-deletes would record: a version
// built on the chain wouldn't restore, and a full version of no files
// records nothing, so the sync would say it was unchanged while the dataset
// kept every file.
func TestSync_AFullVersionInPlaceOfAChainOfTwoRootsIsGuarded(t *testing.T) {
	t.Run("a source that lost a file", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "sync-mixed-chain-1870-cap"
		_, b, _, m2 := mixedChain1870(t, e, prefix)
		require.NoError(t, os.Remove(filepath.Join(b, "x.txt")))
		touchFile(t, b, "y.txt", "cargoship-test 1870 y, v3\n", time.Now().Add(-time.Hour))

		out, err := runOut(t, NewSyncCmd(), b, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--ignore-budget")
		var capErr *manifest.DeletionCapError
		require.ErrorAs(t, err, &capErr, "a full version without 3 of the dataset's 4 files: %s", out)
		assert.True(t, capErr.Full)
		assert.Equal(t, m2.UploadID, capErr.PreviousUploadID)
		assert.Len(t, deletionTestVersions(t, e, prefix), 2, "no version is written")
	})
	t.Run("an empty source", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "sync-mixed-chain-1870-empty"
		_, b, _, m2 := mixedChain1870(t, e, prefix)
		for rel := range files1870 {
			require.NoError(t, os.Remove(filepath.Join(b, rel)))
		}

		out, err := runOut(t, NewSyncCmd(), b, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--ignore-budget",
			"--allow-empty-source", "--track-deletes", "--max-delete-percent", "100")
		require.Error(t, err, "the files can't be recorded deleted: %s", out)
		assert.ErrorContains(t, err, "refusing to record the files of "+b+" deleted on upload "+m2.UploadID)
		assert.ErrorContains(t, err, "records 2 source roots")
		assert.Len(t, deletionTestVersions(t, e, prefix), 2, "no version is written")
	})
}
