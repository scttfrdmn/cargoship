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

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// otherRootCycle1923 stores, under a cycle's prefix, a version of a 4-file
// source as an agent before v0.52.0 recorded it, of "./src", for a writer
// with no manifest cache, which reads its versions from S3 and so keeps no
// record of how many files its cycles found (#1803, #1782). It returns the
// cycle's params, now of the absolute root, and the version.
func otherRootCycle1923(t *testing.T, e *uploadEmulator) (syncRunParams, string) {
	t.Helper()
	ctx := context.Background()
	parent := uncleanRootTree(t)
	src := filepath.Join(parent, "src")
	for _, rel := range []string{"c.txt", "d.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(src, rel), []byte("cargoship-test 1923 "+rel+"\n"), 0o600))
	}
	p := fleetCycleParams(t, e, "src", e.s3)
	p.manifestCache = nil // the version is read from S3, as stored, and no count is kept
	p.sourcePath = "./src"
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := res.Result.UploadID
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, v1)
	require.NoError(t, err)
	require.Len(t, m1.Files, 4)
	m1.SourcePath = "./src" // as a writer before #1782 recorded it
	require.NoError(t, m1.UploadToS3(ctx, e.s3, true))
	p.sourcePath = src
	return p, v1
}

// TestRunOneSync_AFullVersionInPlaceOfAnotherRootWithNoCountIsCapped pins
// #1923. A cycle that changes a source whose version records another root
// uploads a full version of the dataset in place of one built on it (#1803).
// That full version was checked against the writer's count of its own
// source, and, with no count, only for an empty source: a writer with no
// manifest cache keeps none. A source that lost 3 of its 4 files, as a
// partial mount does, and changed the fourth, got a 1-file full version, and
// a restore of it brought back 1 file of 4. Without track_deletes the guard
// on the version it would have built on counts no deletions, so nothing
// consulted max_delete_percent. It is checked against the dataset now, as
// `cargoship sync --force` checks one.
func TestRunOneSync_AFullVersionInPlaceOfAnotherRootWithNoCountIsCapped(t *testing.T) {
	e := newUploadEmulator(t)
	p, v1 := otherRootCycle1923(t, e)
	for _, rel := range []string{"a.txt", "sub/b.txt", "c.txt"} {
		require.NoError(t, os.Remove(filepath.Join(p.sourcePath, filepath.FromSlash(rel))))
	}
	touchFile(t, p.sourcePath, "d.txt", "cargoship-test 1923 d, v2\n", time.Now().Add(-time.Hour))

	_, err := runOneSync(context.Background(), p)
	var capErr *manifest.DeletionCapError
	require.ErrorAs(t, err, &capErr, "a full version without 3 of the dataset's 4 files: %v", err)
	t.Log(err)
	assert.True(t, capErr.Full)
	assert.Equal(t, v1, capErr.PreviousUploadID)
	assert.Equal(t, 3, capErr.Deleted)
	assert.Equal(t, 4, capErr.PreviousFiles)
	assert.ErrorContains(t, err, "max_delete_percent on this watch path in the config")
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 1, "no version is written")
}

// TestRunOneSync_AFullVersionInPlaceOfAnotherRootWithNoCountUnderTheCap is
// #1923's positive control: a source that lost 1 of its 4 files, under the
// cap, gets its full version, which leaves the lost file out.
func TestRunOneSync_AFullVersionInPlaceOfAnotherRootWithNoCountUnderTheCap(t *testing.T) {
	e := newUploadEmulator(t)
	p, v1 := otherRootCycle1923(t, e)
	require.NoError(t, os.Remove(filepath.Join(p.sourcePath, "c.txt")))
	touchFile(t, p.sourcePath, "d.txt", "cargoship-test 1923 d, v2\n", time.Now().Add(-time.Hour))

	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err, "1 of 4 files, under the cap")
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	assert.Contains(t, res.ParentWarning, v1)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	assert.Len(t, vs[1].Files, 3)
}

// TestRunOneSync_AnExpiredCacheWithAnUnusableRecordIsCapped pins #1923's
// re-check of #1639's expired-cache full version, with a record that is
// there but can't be used. That read as no record, so the full version a
// write-only writer uploads at expiry was checked only for an empty source:
// a source that lost 6 of its 10 files got a full version of the 4 left. An
// unusable record wasn't the operator's choice, so the full version is
// checked against the dataset, and the refusal names the record's removal,
// the way past a real loss, after which the next cycle uploads it.
//
// The record present and usable is refused against its count, and removed
// goes through: TestRunOneSync_HalfMountedShareKeepsTheLastScan pins both.
func TestRunOneSync_AnExpiredCacheWithAnUnusableRecordIsCapped(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := res.Result.UploadID

	removeFiles(t, src, 0, 6) // 4 of the 10 left
	record := p.manifestCache.LastScanPath(cacheKeyFor(p))
	require.FileExists(t, record)
	require.NoError(t, os.WriteFile(record, []byte("{cargoship-test 1923"), 0o600))
	expireToAFullVersion(t, e, p)

	_, err = runOneSync(ctx, p)
	var capErr *manifest.DeletionCapError
	require.ErrorAs(t, err, &capErr, "a full version without 6 of the dataset's 10 files: %v", err)
	t.Log(err)
	assert.True(t, capErr.Full)
	assert.Equal(t, v1, capErr.PreviousUploadID)
	assert.Equal(t, 10, capErr.PreviousFiles, "checked against the dataset")
	assert.Equal(t, record, capErr.UnusableRecord)
	assert.ErrorContains(t, err, "delete the record of how many files this writer's cycles found, which can't be used, "+
		"with `docker compose exec ghostship rm '"+record+"'`")
	require.Len(t, deletionTestVersions(t, e, p.prefix), 1, "nothing is recorded")

	// The files are really gone: the removal the refusal names.
	require.NoError(t, os.Remove(record))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	assert.Len(t, vs[1].Files, 4)
}

// TestSync_AForcedFullVersionOfAChainOfTwoRootsWarnsOnlyOnceGuarded pins
// #1923's nit: `sync --force` on a chain of two roots said that its full
// version "leaves out" the other root's files before its guard ran, so a
// sync the guard refused said what the version it didn't write left out,
// then refused it. The warning is printed once the guards pass, as #1884's
// review round 3 made the mixed chain's.
func TestSync_AForcedFullVersionOfAChainOfTwoRootsWarnsOnlyOnceGuarded(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "sync-force-two-roots-1923-cap"
		_, b, _, m2 := mixedChainOf1870(t, e, prefix, filesA3of1870, filesB4of1870)
		for _, rel := range []string{"w.txt", "x.txt", "z.txt"} {
			require.NoError(t, os.Remove(filepath.Join(b, rel)))
		}

		out, err := runOut(t, NewSyncCmd(), b, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--ignore-budget", "--force")
		var capErr *manifest.DeletionCapError
		require.ErrorAs(t, err, &capErr, "a full version without 3 of B's 4 files: %s", out)
		assert.Equal(t, m2.UploadID, capErr.PreviousUploadID)
		assert.Equal(t, 4, capErr.PreviousFiles, "B's files only")
		assert.NotContains(t, out, "This full version leaves out", "nothing is written, so nothing is left out")
		assert.NotContains(t, out, "holds files of another directory than its source root")
		assert.Len(t, deletionTestVersions(t, e, prefix), 2, "no version is written")
	})
	t.Run("guarded, then warned", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "sync-force-two-roots-1923-ok"
		a, b, _, _ := mixedChainOf1870(t, e, prefix, filesA3of1870, filesB4of1870)
		require.NoError(t, os.Remove(filepath.Join(b, "w.txt")))

		out, err := runOut(t, NewSyncCmd(), b, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--ignore-budget", "--force")
		require.NoError(t, err, "1 of B's 4 files, under the cap: %s", out)
		assert.Contains(t, out, "This full version leaves out")
		assert.Contains(t, out, filepath.ToSlash(filepath.Join(a, "x.txt")), "it names the other root's files")
		assert.Len(t, deletionTestVersions(t, e, prefix), 3)
	})
}
