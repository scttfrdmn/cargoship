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

// filesA1870 are the files of #1870's directory A: B's paths, with other
// bytes.
var filesA1870 = map[string]string{"x.txt": "cargoship-test 1870 x, of A, v1\n", "y.txt": "cargoship-test 1870 y, of A, v1\n"}

// filesA3of1870 are three files of directory A, for a dataset in which the
// files of A outnumber those of B: a guard that counted them refused B.
var filesA3of1870 = map[string]string{"x.txt": "cargoship-test 1870 x, of A, v1\n",
	"y.txt": "cargoship-test 1870 y, of A, v1\n", "z.txt": "cargoship-test 1870 z, of A, v1\n"}

// mixedChain1870 stores, under prefix, #1870's chain of two source roots:
// v1, an upload of directory A, and v2, an `upload --incremental
// --prev-manifest v1 --allow-mixed-roots` of directory B, as a writer before
// v0.52.0 wrote without the flag (#1713). It returns the two roots, each with
// its links resolved, as the upload records it, and the two versions.
func mixedChain1870(t *testing.T, e *uploadEmulator, prefix string) (a, b string, m1, m2 *manifest.Manifest) {
	t.Helper()
	return mixedChainOf1870(t, e, prefix, filesA1870, files1870)
}

// mixedChainOf1870 is mixedChain1870 of an A that holds filesA and a B that
// holds filesB.
func mixedChainOf1870(t *testing.T, e *uploadEmulator, prefix string, filesA, filesB map[string]string) (a, b string,
	m1, m2 *manifest.Manifest) {
	t.Helper()
	var err error
	a, err = filepath.EvalSymlinks(writeSourceTree(t, filesA))
	require.NoError(t, err)
	b, err = filepath.EvalSymlinks(writeSourceTree(t, filesB))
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
	require.Len(t, m2.Files, len(filesB), "v2 holds every file of B")
	return a, b, m1, m2
}

// forkOfA1870 changes x.txt in a and stores an `upload --incremental
// --prev-manifest` of it on m1 under prefix: a version of A's own chain,
// numbered from the dataset's HEAD (#1562), so after every version of it
// before (want). It returns the version.
func forkOfA1870(t *testing.T, e *uploadEmulator, prefix, a string, m1 *manifest.Manifest, want int) *manifest.Manifest {
	t.Helper()
	known := make([]string, 0, 4)
	for _, m := range deletionTestVersions(t, e, prefix) {
		known = append(known, m.UploadID)
	}
	touchFile(t, a, "x.txt", "cargoship-test 1870 x, of A, v2\n", time.Now().Add(-time.Hour))
	out, err := e.upload(t, a, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, m1.UploadID))
	require.NoError(t, err, out)
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, e.newUploadID(t, prefix, known...))
	require.NoError(t, err)
	require.Equal(t, m1.UploadID, m.PreviousManifestID)
	require.Equal(t, m1.DatasetID, m.DatasetID)
	require.Equal(t, want, m.VersionOrdinal, "numbered from the dataset's HEAD")
	return m
}

// assertOtherRootNamed checks that warning, what a sync of b said of the
// full version it uploads in place of a chain of two roots, names the files
// of a, the other root, which the version leaves out uncounted.
func assertOtherRootNamed(t *testing.T, warning, a, b string, filesA map[string]string) {
	t.Helper()
	assert.Contains(t, warning, filesCount(len(filesA))+" of the dataset outside "+filepath.ToSlash(b))
	for rel := range filesA {
		assert.Contains(t, warning, filepath.ToSlash(filepath.Join(a, rel)))
	}
	assert.Contains(t, warning, "doesn't count them")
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
	// #1870 review round 2: it says the newest version doesn't restore
	// without the flag, and what writes one that does.
	assert.Contains(t, out, "upload "+m2.UploadID+", this dataset's newest version, is of a version chain that records 2 "+
		"source roots")
	assert.Contains(t, out, "restores only with --allow-mixed-roots")
	assert.Contains(t, out, "The next sync with a change uploads a full version of the dataset that restores without it, "+
		"and so does `cargoship sync --force` now")
	assert.NotContains(t, out, "uploads every file again", "a sync with no changes writes nothing")

	touchFile(t, b, "y.txt", "cargoship-test 1870 y, v3\n", time.Now().Add(-time.Hour))
	out, err = runOut(t, NewSyncCmd(), b, dest, "--region", testRegion, "--ignore-budget", "--dry-run")
	require.NoError(t, err, out)
	assert.Len(t, deletionTestVersions(t, e, prefix), 2, "a dry run writes nothing")
	assert.Contains(t, out, "would upload every file again as a full version", "a dry run says what the sync would do")
	assert.Contains(t, out, "It would also leave out the 2 files of the dataset outside "+filepath.ToSlash(b))

	out, err = runOut(t, NewSyncCmd(), b, dest, "--region", testRegion, "--ignore-budget")
	require.NoError(t, err, out)
	t.Log(out)
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	m3 := vs[2]
	assertFullVersionOf1870(t, a, b, m1, m2, m3, out)
	assertOtherRootNamed(t, out, a, b, filesA1870)
	assert.Equal(t, m2.UploadID, m3.ReplacesManifestID,
		"#1890 review round 4: it records the version it replaced, the dataset's only head")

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
			p.dryRun = true
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			assert.Contains(t, res.ParentWarning, "This dry run would upload every file again as a full version",
				"a dry run says what the cycle would do")
			assert.Contains(t, res.ParentWarning, "It would also leave out the 2 files of the dataset outside "+
				filepath.ToSlash(b))
			assert.Len(t, deletionTestVersions(t, e, prefix), 2, "a dry run writes nothing")
			p.dryRun = false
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
			assertOtherRootNamed(t, res.ParentWarning, a, b, filesA1870)
			assert.Equal(t, m2.UploadID, m3.ReplacesManifestID, "#1890 review round 4: it records the version it "+
				"replaced: the writer's own last version, as its cache names it, or the dataset's only head")

			want := map[string]string{"x.txt": files1870["x.txt"], "y.txt": "cargoship-test 1870 y, v3\n"}
			assert.Equal(t, want, restoredTree(t, e, p.prefix, m3.UploadID), "the newest version restores")
		})
	}
}

// filesB4of1870 are four files of directory B, for #1870's guard tests.
var filesB4of1870 = map[string]string{"w.txt": "cargoship-test 1870 w, of B\n", "x.txt": "cargoship-test 1870 x, of B\n",
	"y.txt": "cargoship-test 1870 y, of B\n", "z.txt": "cargoship-test 1870 z, of B\n"}

// TestSync_AFullVersionInPlaceOfAChainOfTwoRootsIsGuarded pins #1870: the
// full version a sync uploads in place of one built on a chain of two roots
// leaves out every file of its root the scan doesn't find, so it is checked
// as a --force version is (#1639). Review round 2: against the files of its
// own root only. The files of the other root aren't the sync's to find, so a
// guard that counted them refused a sync of B that lost one of its four
// files, since A's three made it four of seven; the warning names them. That
// warning prints before the guard, so a sync it refuses says why it was a
// full version. A source that lost most of its files, as a partial mount
// does, is still refused over the cap. So is an empty source whose deletions
// --allow-empty-source --track-deletes would record: a version built on the
// chain wouldn't restore, and a full version of no files records nothing, so
// the sync would say it was unchanged while the dataset kept every file.
func TestSync_AFullVersionInPlaceOfAChainOfTwoRootsIsGuarded(t *testing.T) {
	t.Run("a source that lost a file of its own", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "sync-mixed-chain-1870-own"
		a, b, m1, m2 := mixedChainOf1870(t, e, prefix, filesA3of1870, filesB4of1870)
		require.NoError(t, os.Remove(filepath.Join(b, "w.txt")))
		touchFile(t, b, "y.txt", "cargoship-test 1870 y, v3\n", time.Now().Add(-time.Hour))

		out, err := runOut(t, NewSyncCmd(), b, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--ignore-budget")
		require.NoError(t, err, "1 of B's 4 files, under the cap; A's 3 aren't B's: %s", out)
		vs := deletionTestVersions(t, e, prefix)
		require.Len(t, vs, 3)
		assertFullVersionOf1870(t, a, b, m1, m2, vs[2], out)
		assert.Contains(t, out, "It leaves out 1 of the dataset's files under "+filepath.ToSlash(b)+", which the scan "+
			"doesn't find")
		assertOtherRootNamed(t, out, a, b, filesA3of1870)
		// #1884 review round 3: the delta against the version it would build
		// on is named apart from the full version's.
		assert.Contains(t, out, "✅ Delta against upload "+m2.UploadID+": ")
		assert.Contains(t, out, "✅ Delta of the full version: ")
		assert.Equal(t, map[string]string{"x.txt": filesB4of1870["x.txt"], "y.txt": "cargoship-test 1870 y, v3\n",
			"z.txt": filesB4of1870["z.txt"]}, restoredTree(t, e, prefix, vs[2].UploadID))
	})
	t.Run("a source that lost most of its own files", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "sync-mixed-chain-1870-cap"
		_, b, _, m2 := mixedChainOf1870(t, e, prefix, filesA3of1870, filesB4of1870)
		for _, rel := range []string{"w.txt", "x.txt", "z.txt"} {
			require.NoError(t, os.Remove(filepath.Join(b, rel)))
		}
		touchFile(t, b, "y.txt", "cargoship-test 1870 y, v3\n", time.Now().Add(-time.Hour))

		out, err := runOut(t, NewSyncCmd(), b, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--ignore-budget")
		var capErr *manifest.DeletionCapError
		require.ErrorAs(t, err, &capErr, "a full version without 3 of B's 4 files: %s", out)
		assert.True(t, capErr.Full)
		assert.Equal(t, m2.UploadID, capErr.PreviousUploadID)
		assert.Equal(t, 3, capErr.Deleted, "B's files only")
		assert.Equal(t, 4, capErr.PreviousFiles, "B's files only")
		assert.ErrorContains(t, err, "The sync would upload a full version since upload "+m2.UploadID+", the version it "+
			"would build on, is of a version chain that records 2 source roots", "the refusal says why the version was a full one")
		// #1884 review round 3: the warning, printed first, said the sync
		// uploads the full version it then refused.
		assert.NotContains(t, out, "This sync uploads every file again")
		assert.Len(t, deletionTestVersions(t, e, prefix), 2, "no version is written")
	})
	t.Run("an empty source", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "sync-mixed-chain-1870-empty"
		a, b, _, m2 := mixedChain1870(t, e, prefix)
		for rel := range files1870 {
			require.NoError(t, os.Remove(filepath.Join(b, rel)))
		}

		out, err := runOut(t, NewSyncCmd(), b, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--ignore-budget",
			"--allow-empty-source", "--track-deletes", "--max-delete-percent", "100")
		require.Error(t, err, "the files can't be recorded deleted: %s", out)
		assert.ErrorContains(t, err, "refusing to record the files of "+b+" deleted on upload "+m2.UploadID)
		assert.ErrorContains(t, err, "records 2 source roots")
		// #1870 review round 2: deleting the versions deletes A's backup too.
		assert.ErrorContains(t, err, "The dataset's versions also hold 2 files outside "+filepath.ToSlash(b)+", such as "+
			filepath.ToSlash(filepath.Join(a, "x.txt"))+", which uploads of another directory recorded, so deleting them "+
			"with `cargoship delete` deletes the backup of those files too")
		assert.Len(t, deletionTestVersions(t, e, prefix), 2, "no version is written")
	})
}

// TestSync_ATrackDeletesSyncOfAChainOfTwoRootsCountsItsOwnRoot pins #1870's
// review round 2 (I1) for `cargoship sync`. With --track-deletes, the delta
// against a chain of two roots put the files of the other root among the
// deleted, since the scan of B doesn't hold them, and the incremental guard
// ran before the sync decided on a full version: a sync of B with nothing
// changed was refused, "refusing to record 3 of the 5 files ... deleted", at
// every run. The sync now judges the chain first and diffs against its own
// root's files: with nothing changed it writes nothing, and with a change it
// uploads the full version.
func TestSync_ATrackDeletesSyncOfAChainOfTwoRootsCountsItsOwnRoot(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "sync-mixed-chain-1870-track"
	a, b, m1, m2 := mixedChainOf1870(t, e, prefix, filesA3of1870, files1870)
	dest := "s3://" + e.bucket + "/" + prefix

	out, err := runOut(t, NewSyncCmd(), b, dest, "--region", testRegion, "--ignore-budget", "--track-deletes")
	require.NoError(t, err, "B's files are all there: %s", out)
	assert.Contains(t, out, "No changes detected")
	assert.Len(t, deletionTestVersions(t, e, prefix), 2, "a sync with no changes writes nothing")

	touchFile(t, b, "y.txt", "cargoship-test 1870 y, v3\n", time.Now().Add(-time.Hour))
	out, err = runOut(t, NewSyncCmd(), b, dest, "--region", testRegion, "--ignore-budget", "--track-deletes")
	require.NoError(t, err, out)
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	assertFullVersionOf1870(t, a, b, m1, m2, vs[2], out)
	assertOtherRootNamed(t, out, a, b, filesA3of1870)
	assert.Equal(t, map[string]string{"x.txt": files1870["x.txt"], "y.txt": "cargoship-test 1870 y, v3\n"},
		restoredTree(t, e, prefix, vs[2].UploadID))
}

// TestRunOneSync_ATrackDeletesCycleOfAChainOfTwoRootsCountsItsOwnRoot pins
// #1870's review round 2 (I1) for a `ghostship run` cycle with
// track_deletes: the cycle failed at every interval, as the sync did.
func TestRunOneSync_ATrackDeletesCycleOfAChainOfTwoRootsCountsItsOwnRoot(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "writers/w1"
	a, b, m1, m2 := mixedChainOf1870(t, e, prefix, filesA3of1870, files1870)
	p := fleetCycleParams(t, e, b, e.s3)
	p.manifestCache = nil // the version is read from S3, as stored
	p.trackDeletes = true

	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "B's files are all there")
	require.True(t, res.NoChanges, "nothing of B changed: %+v", res.Delta)
	assert.Empty(t, res.Delta.Deleted)

	touchFile(t, b, "y.txt", "cargoship-test 1870 y, v3\n", time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	m3, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, res.Result.UploadID)
	require.NoError(t, err)
	assertFullVersionOf1870(t, a, b, m1, m2, m3, res.ParentWarning)
	assertOtherRootNamed(t, res.ParentWarning, a, b, filesA3of1870)
	assert.Equal(t, map[string]string{"x.txt": files1870["x.txt"], "y.txt": "cargoship-test 1870 y, v3\n"},
		restoredTree(t, e, p.prefix, m3.UploadID))
}

// TestRunOneSync_AChainOfTwoRootsWhoseNewestVersionIsOfAnotherRoot pins
// #1870's review round 2 for a cycle whose version records another root
// than its own (#1803), "./src" for "/abs/src", of a chain whose older
// version is of directory A. The cycle diffs against the files of its own
// root, as on any chain of two roots: with track_deletes, a delta against
// the whole dataset deleted A's files, and the incremental guard refused the
// cycle of an unchanged source.
func TestRunOneSync_AChainOfTwoRootsWhoseNewestVersionIsOfAnotherRoot(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	parent := uncleanRootTree(t)
	src := filepath.Join(parent, "src")
	const prefix = "writers/w1"
	a, err := filepath.EvalSymlinks(writeSourceTree(t, filesA3of1870))
	require.NoError(t, err)
	out, err := e.upload(t, a, prefix)
	require.NoError(t, err, out)
	v1 := e.newUploadID(t, prefix)
	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1),
		"--allow-mixed-roots")
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, prefix, v1)
	// v2 as an agent before #1782 recorded it: the root as written, the
	// files under the cleaned path the walk gave.
	m2, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v2)
	require.NoError(t, err)
	m2.SourcePath = "./src"
	for i := range m2.Files {
		rel, err := filepath.Rel(src, filepath.FromSlash(m2.Files[i].Path))
		require.NoError(t, err)
		m2.Files[i].Path = filepath.ToSlash(filepath.Join("src", rel))
	}
	require.NoError(t, m2.UploadToS3(ctx, e.s3, true))
	p := fleetCycleParams(t, e, src, e.s3)
	p.manifestCache = nil // the version is read from S3, as stored
	p.trackDeletes = true
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	require.True(t, otherRoot(m2, p.sourcePath), "v2 records another root than the cycle's")

	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "the files of src are all there")
	require.True(t, res.NoChanges, "nothing of src changed: %+v", res.Delta)

	touchFile(t, src, "a.txt", "cargoship-test 1782 a, v2\n", time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	m3, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, res.Result.UploadID)
	require.NoError(t, err)
	assert.Equal(t, manifest.SyncTypeFull, m3.SyncType)
	assert.Empty(t, m3.PreviousManifestID)
	assert.Equal(t, m1.DatasetID, m3.DatasetID, "the version stays in the dataset")
	assert.Equal(t, 3, m3.VersionOrdinal)
	assert.Contains(t, res.ParentWarning, "is of a version chain that records 2 source roots")
	assertOtherRootNamed(t, res.ParentWarning, a, "./src", filesA3of1870)
	assert.Equal(t, map[string]string{"a.txt": "cargoship-test 1782 a, v2\n", "sub/b.txt": files1782["sub/b.txt"]},
		restoredTree(t, e, prefix, m3.UploadID))
}

// TestRunOneSync_AnEmptySourceOnAChainOfTwoRootsIsRefused pins #1870's
// review round 2 for a `ghostship run` cycle with allow_empty_source and
// track_deletes, as `cargoship sync` refuses one: the full version a cycle
// uploads in place of the chain records nothing when the source holds no
// files, so the cycle reported no changes, and its heartbeat said it
// uploaded a full version, while the dataset kept every file.
func TestRunOneSync_AnEmptySourceOnAChainOfTwoRootsIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "writers/w1"
	_, b, _, m2 := mixedChain1870(t, e, prefix)
	for rel := range files1870 {
		require.NoError(t, os.Remove(filepath.Join(b, rel)))
	}
	p := fleetCycleParams(t, e, b, e.s3)
	p.manifestCache = nil // the version is read from S3, as stored
	p.allowEmptySource, p.trackDeletes, p.maxDeletePercent = true, true, 100

	res, err := runOneSync(context.Background(), p)
	require.Error(t, err, "the files can't be recorded deleted: %+v", res)
	assert.ErrorContains(t, err, "refusing to record the files of "+b+" deleted on upload "+m2.UploadID)
	assert.Len(t, deletionTestVersions(t, e, prefix), 2, "no version is written")
}

// TestSync_ForceOnAChainOfTwoRootsCountsItsOwnRoot pins #1870's review round
// 2: a sync with no changes on a chain of two roots names `cargoship sync
// --force` as what uploads a full version that restores, and the full
// version --force uploads is guarded against the files of its own root, as
// the one a sync with changes uploads is. Counted against A's three files
// too, it was refused: three of five.
func TestSync_ForceOnAChainOfTwoRootsCountsItsOwnRoot(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "sync-mixed-chain-1870-force"
	a, b, m1, _ := mixedChainOf1870(t, e, prefix, filesA3of1870, files1870)

	out, err := runOut(t, NewSyncCmd(), b, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--ignore-budget",
		"--force")
	require.NoError(t, err, "B's files are all there: %s", out)
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	m3 := vs[2]
	assert.Equal(t, manifest.SyncTypeFull, m3.SyncType)
	assert.Equal(t, m1.DatasetID, m3.DatasetID, "the version stays in the dataset")
	assert.Equal(t, 3, m3.VersionOrdinal)
	assertOtherRootNamed(t, out, a, b, filesA3of1870)
	assert.Equal(t, files1870, restoredTree(t, e, prefix, m3.UploadID), "the newest version restores")
}

// TestSync_ForceOfAnEmptySourceOnAChainOfTwoRootsAdvisesWhatWorks pins
// #1884's review round 3 (N-2). `sync --force --allow-empty-source
// --max-delete-percent 100` of an empty source on a chain of two roots is
// refused, as a full version of no files records nothing, and advised "run
// sync without --force, with --allow-empty-source --track-deletes", which
// refuses it too on such a chain. It now says so, and what deleting the
// dataset's versions deletes.
func TestSync_ForceOfAnEmptySourceOnAChainOfTwoRootsAdvisesWhatWorks(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "sync-mixed-chain-1870-force-empty"
	a, b, _, m2 := mixedChain1870(t, e, prefix)
	for rel := range files1870 {
		require.NoError(t, os.Remove(filepath.Join(b, rel)))
	}
	dest := "s3://" + e.bucket + "/" + prefix

	out, err := runOut(t, NewSyncCmd(), b, dest, "--region", testRegion, "--ignore-budget", "--force",
		"--allow-empty-source", "--max-delete-percent", "100")
	require.Error(t, err, out)
	assert.ErrorContains(t, err, "refusing to upload a full version of "+b+" in place of upload "+m2.UploadID)
	assert.ErrorContains(t, err, "is of a version chain that records 2 source roots")
	assert.ErrorContains(t, err, "so a sync without --force refuses to record the files deleted too")
	assert.NotContains(t, err.Error(), "run sync without --force", "that is refused too")
	assert.ErrorContains(t, err, "deleting them with `cargoship delete` deletes the backup of those files too")
	assert.ErrorContains(t, err, filepath.ToSlash(filepath.Join(a, "x.txt")))

	// What it no longer advises is refused, as it says.
	_, err = runOut(t, NewSyncCmd(), b, dest, "--region", testRegion, "--ignore-budget",
		"--allow-empty-source", "--track-deletes", "--max-delete-percent", "100")
	assert.ErrorContains(t, err, "refusing to record the files of "+b+" deleted on upload "+m2.UploadID)
	assert.Len(t, deletionTestVersions(t, e, prefix), 2, "no version is written")
}

// TestSync_AFullVersionInPlaceOfAChainOfTwoRootsIsNumberedAfterEveryVersion
// pins #1870's review round 2 (I3) for `cargoship sync`. The full version was
// numbered after the versions of the chain it replaced, so when the dataset
// had forked, as an `upload --incremental --prev-manifest v1` of A numbers
// its version 3 from the dataset's HEAD (#1562), the full version was
// numbered 3 too. It is numbered after every version of the dataset stored.
func TestSync_AFullVersionInPlaceOfAChainOfTwoRootsIsNumberedAfterEveryVersion(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "sync-mixed-chain-1870-fork"
	a, b, m1, _ := mixedChain1870(t, e, prefix)
	forkOfA1870(t, e, prefix, a, m1, 3)

	touchFile(t, b, "y.txt", "cargoship-test 1870 y, v4\n", time.Now().Add(-time.Hour))
	out, err := runOut(t, NewSyncCmd(), b, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--ignore-budget")
	require.NoError(t, err, out)
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 4)
	m4 := vs[3]
	assert.Equal(t, manifest.SyncTypeFull, m4.SyncType)
	assert.Equal(t, m1.DatasetID, m4.DatasetID)
	assert.Equal(t, 4, m4.VersionOrdinal, "after version 3, of A")
	assert.Empty(t, m4.ReplacesManifestID, "#1890 review round 4: the dataset forks, so it records neither head")
}

// TestRunOneSync_AFullVersionInPlaceOfAnotherRootIsNumberedAfterEveryVersion
// pins #1870's review round 2 (I3) for a `ghostship run` cycle that reads
// its manifests: the full version it uploads in place of a chain of two
// roots, and the one in place of a version of another root (#1803), were
// numbered after the version replaced alone.
func TestRunOneSync_AFullVersionInPlaceOfAnotherRootIsNumberedAfterEveryVersion(t *testing.T) {
	t.Run("a chain of two roots", func(t *testing.T) {
		e := newUploadEmulator(t)
		ctx := context.Background()
		const prefix = "writers/w1"
		a, b, m1, _ := mixedChain1870(t, e, prefix)
		forkOfA1870(t, e, prefix, a, m1, 3)
		p := fleetCycleParams(t, e, b, e.s3)
		p.manifestCache = nil // the version is read from S3, as stored

		touchFile(t, b, "y.txt", "cargoship-test 1870 y, v4\n", time.Now().Add(-time.Hour))
		res, err := runOneSync(ctx, p)
		require.NoError(t, err)
		m4, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, res.Result.UploadID)
		require.NoError(t, err)
		assert.Equal(t, manifest.SyncTypeFull, m4.SyncType)
		assert.Equal(t, m1.DatasetID, m4.DatasetID)
		assert.Equal(t, 4, m4.VersionOrdinal, "after version 3, of A")
		assert.Empty(t, m4.ReplacesManifestID, "#1890 review round 4: the dataset forks, so it records neither head")
	})
	t.Run("a version of another root", func(t *testing.T) {
		e := newUploadEmulator(t)
		ctx := context.Background()
		parent := uncleanRootTree(t)
		p := fleetCycleParams(t, e, "src", e.s3)
		p.manifestCache = nil // the version is read from S3, as stored
		p.sourcePath = "./src"
		res, err := runOneSync(ctx, p)
		require.NoError(t, err)
		v1 := res.Result.UploadID
		m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, v1)
		require.NoError(t, err)
		m1.SourcePath = "./src" // as a writer before #1782 recorded it
		require.NoError(t, m1.UploadToS3(ctx, e.s3, true))
		c := writeSourceTree(t, map[string]string{"c.txt": "cargoship-test 1870 c\n"})
		out, err := e.upload(t, c, p.prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, p.prefix, v1),
			"--allow-mixed-roots")
		require.NoError(t, err, out)
		mc, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, e.newUploadID(t, p.prefix, v1))
		require.NoError(t, err)
		require.Equal(t, 2, mc.VersionOrdinal)
		require.Equal(t, m1.DatasetID, mc.DatasetID)

		p.sourcePath = filepath.Join(parent, "src")
		touchFile(t, p.sourcePath, "a.txt", "cargoship-test 1782 a, v2\n", time.Now().Add(-time.Hour))
		res, err = runOneSync(ctx, p)
		require.NoError(t, err)
		require.Contains(t, res.ParentWarning, "records its source root as ./src", "the #1803 full version")
		m3, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, res.Result.UploadID)
		require.NoError(t, err)
		assert.Equal(t, manifest.SyncTypeFull, m3.SyncType)
		assert.Equal(t, m1.DatasetID, m3.DatasetID)
		assert.Equal(t, 3, m3.VersionOrdinal, "after version 2, of C")
		assert.Empty(t, m3.ReplacesManifestID,
			"#1890 review round 4: C's version builds on v1, so v1 isn't the dataset's only head, and it records none")
	})
}

// TestSync_TheMixedChainWarningPrintsUnderQuiet pins #1870's review round 2:
// the warning that a sync uploads a full version in place of a chain of two
// roots, and the note that a sync with no changes leaves a newest version
// that restores only with --allow-mixed-roots, change what the dataset holds
// and what restores, so they print on the command's stderr under --quiet, as
// #1854's mode-mix warning does.
func TestSync_TheMixedChainWarningPrintsUnderQuiet(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "sync-mixed-chain-1870-quiet"
	_, b, _, m2 := mixedChain1870(t, e, prefix)
	dest := "s3://" + e.bucket + "/" + prefix

	stdout, stderr, err := runStreams1854(t, NewSyncCmd(), b, dest, "--region", testRegion, "--ignore-budget", "--quiet")
	require.NoError(t, err, stdout+stderr)
	assert.Contains(t, stderr, "⚠️  upload "+m2.UploadID+", this dataset's newest version")
	assert.NotContains(t, stdout, m2.UploadID)

	touchFile(t, b, "y.txt", "cargoship-test 1870 y, v3\n", time.Now().Add(-time.Hour))
	stdout, stderr, err = runStreams1854(t, NewSyncCmd(), b, dest, "--region", testRegion, "--ignore-budget", "--quiet")
	require.NoError(t, err, stdout+stderr)
	assert.Contains(t, stderr, "⚠️  upload "+m2.UploadID+", the version this sync would build on")
	assert.Contains(t, stderr, "full version")
	assert.NotContains(t, stdout, m2.UploadID)
	assert.Len(t, deletionTestVersions(t, e, prefix), 3)
}

// TestRunOneSync_AFullVersionInPlaceOfAChainOfTwoRootsIsCheckedAgainstTheCount
// pins #1870: the full version a cycle uploads in place of a chain of two
// roots is checked against how many files this writer's cycles found
// (#1639), as the one in place of a version of another root is. Review
// round 2: that is the only check, not the incremental guard against a
// dataset that holds the other root's files too, and the refusal says why
// the version was a full one.
func TestRunOneSync_AFullVersionInPlaceOfAChainOfTwoRootsIsCheckedAgainstTheCount(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "writers/w1"
	_, b, _, m2 := mixedChainOf1870(t, e, prefix, filesA3of1870, filesB4of1870)
	p := fleetCycleParams(t, e, b, e.s3) // reads S3, and keeps the count beside its cache

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges, "nothing changed, and the cycle records the count, 4: %+v", res.Delta)
	require.Equal(t, deltaSourceS3, res.DeltaSource)

	for _, rel := range []string{"w.txt", "x.txt", "z.txt"} {
		require.NoError(t, os.Remove(filepath.Join(b, rel)))
	}
	touchFile(t, b, "y.txt", "cargoship-test 1870 y, v3\n", time.Now().Add(-time.Hour))
	_, err = runOneSync(ctx, p)
	var capErr *manifest.DeletionCapError
	require.ErrorAs(t, err, &capErr, "a full version without 3 of the 4 files this writer found")
	assert.True(t, capErr.Full)
	assert.Equal(t, 4, capErr.PreviousFiles)
	assert.NotEmpty(t, capErr.LastScanRecord, "checked against the writer's count")
	assert.ErrorContains(t, err, "The cycle would upload a full version since upload "+m2.UploadID+", the version it would "+
		"build on, is of a version chain that records 2 source roots")
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 2, "no version is written")
}

// TestRunOneSync_AFullVersionInPlaceOfAChainOfTwoRootsWithNoCountIsGuarded
// pins #1884's review round 3 (I-1). A cycle with no count of what this
// writer's cycles found (no manifest cache, a fresh one, as after a
// container restart with an ephemeral cache, or a record that can't be
// used) checked the full version it uploads in place of a chain of two
// roots only for an empty source. One of B without 3 of its 4 files was
// written, with a warning, and the dataset lost them, while `cargoship sync`
// of the same source refused it. The cycle now checks it as sync does,
// against the dataset's files of its own root: the other root's don't count.
// #1923: with a record that can't be used, the refusal doesn't name its
// removal, which leaves the check as it is.
func TestRunOneSync_AFullVersionInPlaceOfAChainOfTwoRootsWithNoCountIsGuarded(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cache    bool
		unusable bool
	}{
		{"no manifest cache", false, false},
		{"a fresh manifest cache", true, false},
		{"a record that can't be used", true, true},
	} {
		t.Run(tc.name+": a source that lost most of its own files", func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			_, b, _, m2 := mixedChainOf1870(t, e, "writers/w1", filesA3of1870, filesB4of1870)
			p := fleetCycleParams(t, e, b, e.s3)
			if !tc.cache {
				p.manifestCache = nil
			}
			if tc.unusable {
				require.NoError(t, os.MkdirAll(p.manifestCache.Dir(), 0o700))
				require.NoError(t, os.WriteFile(p.manifestCache.LastScanPath(cacheKeyFor(p)), []byte("{cargoship-test 1923"), 0o600))
			}
			for _, rel := range []string{"w.txt", "x.txt", "z.txt"} {
				require.NoError(t, os.Remove(filepath.Join(b, rel)))
			}
			touchFile(t, b, "y.txt", "cargoship-test 1870 y, v3\n", time.Now().Add(-time.Hour))

			_, err := runOneSync(ctx, p)
			var capErr *manifest.DeletionCapError
			require.ErrorAs(t, err, &capErr, "a full version without 3 of B's 4 files, as `cargoship sync` refuses")
			assert.True(t, capErr.Full)
			assert.Equal(t, m2.UploadID, capErr.PreviousUploadID)
			assert.Equal(t, 3, capErr.Deleted, "B's files only")
			assert.Equal(t, 4, capErr.PreviousFiles, "B's files only")
			assert.Empty(t, capErr.LastScanRecord, "there is no count to check against")
			assert.Empty(t, capErr.UnusableRecord, "deleting a record leaves this check as it is")
			assert.NotContains(t, err.Error(), "which can't be used")
			assert.ErrorContains(t, err, "The cycle would upload a full version since upload "+m2.UploadID+", the version "+
				"it would build on, is of a version chain that records 2 source roots")
			assert.Len(t, deletionTestVersions(t, e, p.prefix), 2, "no version is written")
		})
	}
	t.Run("no manifest cache: a source that lost one of its own files", func(t *testing.T) {
		e := newUploadEmulator(t)
		ctx := context.Background()
		a, b, m1, m2 := mixedChainOf1870(t, e, "writers/w1", filesA3of1870, filesB4of1870)
		p := fleetCycleParams(t, e, b, e.s3)
		p.manifestCache = nil
		require.NoError(t, os.Remove(filepath.Join(b, "w.txt")))
		touchFile(t, b, "y.txt", "cargoship-test 1870 y, v3\n", time.Now().Add(-time.Hour))

		res, err := runOneSync(ctx, p)
		require.NoError(t, err, "1 of B's 4 files, under the cap; A's 3 aren't B's")
		m3, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, res.Result.UploadID)
		require.NoError(t, err)
		assertFullVersionOf1870(t, a, b, m1, m2, m3, res.ParentWarning)
		assert.Equal(t, map[string]string{"x.txt": filesB4of1870["x.txt"], "y.txt": "cargoship-test 1870 y, v3\n",
			"z.txt": filesB4of1870["z.txt"]}, restoredTree(t, e, p.prefix, m3.UploadID))
	})
}
