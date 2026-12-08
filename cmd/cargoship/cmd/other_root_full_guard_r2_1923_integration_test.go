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
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestRunOneSync_AFullVersionWithACacheThatNeverRecordedACountIsCapped pins
// #1928's review round 2 (I1). A missing record was taken for an operator's
// reset, so the full version was checked only for an empty source. It is
// also missing on the first cycle with a change after an upgrade from a
// release before v0.52.0, which wrote none, and a relative watch path's
// cache key changes then too (#1717). #1923's repro went through on a
// cache: v1 recorded "./src", the cycle backs up the absolute root, and a
// source that lost 3 of its 4 files got a 1-file full version. A record
// never written here, with no lock beside it, is checked against the
// dataset now. The refused cycle writes neither the record nor its lock, so
// the next cycle is refused again rather than passing against a 1-file
// record, and the refusal says to raise the cap for one cycle, since there
// is no record to delete.
func TestRunOneSync_AFullVersionWithACacheThatNeverRecordedACountIsCapped(t *testing.T) {
	e := newUploadEmulator(t)
	p, v1 := otherRootCycle1923(t, e)
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	p.manifestCache = store // an upgraded agent's cache: no count recorded
	for _, rel := range []string{"a.txt", "sub/b.txt", "c.txt"} {
		require.NoError(t, os.Remove(filepath.Join(p.sourcePath, filepath.FromSlash(rel))))
	}
	touchFile(t, p.sourcePath, "d.txt", "cargoship-test 1923 r2 d, v2\n", time.Now().Add(-time.Hour))
	record := store.LastScanPath(cacheKeyFor(p))

	for cycle := range 2 {
		_, err = runOneSync(context.Background(), p)
		var capErr *manifest.DeletionCapError
		require.ErrorAs(t, err, &capErr, "cycle %d: a full version without 3 of the dataset's 4 files: %v", cycle, err)
		t.Log(err)
		assert.True(t, capErr.Full)
		assert.Equal(t, v1, capErr.PreviousUploadID)
		assert.Equal(t, 4, capErr.PreviousFiles, "checked against the dataset")
		assert.ErrorContains(t, err, "raise the cap with max_delete_percent on this watch path in the config for this one "+
			"cycle (100 turns it off), and put it back once the full version is written: this writer has recorded no "+
			"count of the files its cycles found here")
		assert.NotContains(t, err.Error(), "docker compose exec", "there is no record to delete")
		assert.NoFileExists(t, record, "a refused cycle records no count")
		assert.NoFileExists(t, record+".lock", "nor marks one written")
		assert.Len(t, deletionTestVersions(t, e, p.prefix), 1, "no version is written")
	}
}

// TestRunOneSync_ARemovedRecordStillGoesThrough is #1928 review round 2's
// (iii): the reset a refusal against the count names, deleting the record,
// still gets the full version through. The record's lock stays, and marks
// that a record was written.
func TestRunOneSync_ARemovedRecordStillGoesThrough(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	record := p.manifestCache.LastScanPath(cacheKeyFor(p))
	require.FileExists(t, record)
	fi, err := os.Stat(record + ".lock")
	require.NoError(t, err)
	assert.Positive(t, fi.Size(), "the lock is marked once the record is saved (#1928 review round 3)")

	removeFiles(t, src, 0, 6)
	expireToAFullVersion(t, e, p)
	_, err = runOneSync(ctx, p)
	var capErr *manifest.DeletionCapError
	require.ErrorAs(t, err, &capErr, "refused against the count")
	assert.ErrorContains(t, err, "`docker compose exec ghostship rm '"+record+"'`", "it names the reset")

	require.NoError(t, os.Remove(record))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "the reset gets the full version through")
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	assert.Len(t, vs[1].Files, 4)
	assert.FileExists(t, record, "the full version records its count")
}

// TestRunOneSync_AChainOfTwoRootsRefusedAgainstTheCountNamesTheCap pins
// #1928 review round 2's N1. The refusal of a full version in place of a
// chain of two roots against the writer's count named the record's removal,
// but the next cycle was then checked against the dataset and refused
// again. It names raising the cap.
func TestRunOneSync_AChainOfTwoRootsRefusedAgainstTheCountNamesTheCap(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "writers/w1"
	_, b, _, _ := mixedChainOf1870(t, e, prefix, filesA3of1870, filesB4of1870)
	p := fleetCycleParams(t, e, b, e.s3)
	_, err := runOneSync(ctx, p)
	require.NoError(t, err, "nothing changed, and the cycle records the count, 4")

	for _, rel := range []string{"w.txt", "x.txt", "z.txt"} {
		require.NoError(t, os.Remove(filepath.Join(b, rel)))
	}
	touchFile(t, b, "y.txt", "cargoship-test 1928 y, v3\n", time.Now().Add(-time.Hour))
	_, err = runOneSync(ctx, p)
	var capErr *manifest.DeletionCapError
	require.ErrorAs(t, err, &capErr, "a full version without 3 of the 4 files this writer found")
	t.Log(err)
	assert.NotEmpty(t, capErr.LastScanRecord, "checked against the writer's count")
	assert.NotContains(t, err.Error(), "docker compose exec ghostship rm", "a reset doesn't get past it")
	assert.ErrorContains(t, err, "for this one cycle (100 turns it off), and put it back once the full version is "+
		"written: deleting the record of that count doesn't get past this refusal")

	// The reset it named: refused again, against the dataset. #1928 review
	// round 3 (N3): with no count, the refusal names raising the cap too.
	require.NoError(t, os.Remove(capErr.LastScanRecord))
	_, err = runOneSync(ctx, p)
	require.ErrorAs(t, err, &capErr, "refused again")
	t.Log(err)
	assert.Empty(t, capErr.LastScanRecord, "against the dataset")
	assert.Equal(t, 4, capErr.PreviousFiles, "B's files only")
	assert.ErrorContains(t, err, "for this one cycle (100 turns it off), and put it back once the full version is "+
		"written: a full version in place of a chain of two roots, with no count of this writer's to check it "+
		"against, is checked against the dataset, so there is no record to delete")
}

// TestRunOneSync_ALegacyChainsFullVersionIsCheckedAgainstTheDataset pins
// #1928 review round 2's N3. A chain with unreachable legacy "//" chunks
// gets a full version (#1642). A writer with no manifest cache, or with one
// that never recorded a count, checked it only for an empty source: since
// #1923 it is checked against the dataset.
func TestRunOneSync_ALegacyChainsFullVersionIsCheckedAgainstTheDataset(t *testing.T) {
	for _, cache := range []bool{false, true} {
		name := "no manifest cache"
		if cache {
			name = "a cache that never recorded a count"
		}
		t.Run(name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1928 a\n"})
			p := fleetCycleParams(t, e, src, e.s3)
			if !cache {
				p.manifestCache = nil
			}
			legacy := legacySlashedVersionAt(t, e, p.prefix, p.sourcePath, "a.txt", "b.txt", "c.txt", "d.txt")

			_, err := runOneSync(context.Background(), p)
			var capErr *manifest.DeletionCapError
			require.ErrorAs(t, err, &capErr, "a full version without 3 of the legacy dataset's 4 files: %v", err)
			t.Log(err)
			assert.True(t, capErr.Full)
			assert.Equal(t, legacy.UploadID, capErr.PreviousUploadID)
			assert.Equal(t, 4, capErr.PreviousFiles)
			assert.ErrorContains(t, err, "for this one cycle (100 turns it off)")
		})
	}
}
