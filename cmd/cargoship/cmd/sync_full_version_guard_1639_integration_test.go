//go:build integration

package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// partlyMountedTree is a source of four files, three of them on a
// sub-mount, and the function that unmounts it.
func partlyMountedTree(t *testing.T) (src string, unmount func()) {
	t.Helper()
	src = writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "share/b.txt": "cargoship-test b\n",
		"share/c.txt": "cargoship-test c\n", "share/d.txt": "cargoship-test d\n"})
	return src, func() { require.NoError(t, os.RemoveAll(filepath.Join(src, "share"))) }
}

// assertFullVersionRefused checks that err is the deletion guard's refusal of
// a full version that would leave out 3 of the 4 files of the dataset (#1639):
// for sync --force, the dataset's, and for a ghostship cycle, the count its
// cycles last found (#1639 review).
func assertFullVersionRefused(t *testing.T, err error, optIn string) {
	t.Helper()
	var capErr *manifest.DeletionCapError
	if !assert.True(t, errors.As(err, &capErr), "a full version without 3 of the 4 files must be refused, got %v", err) {
		return
	}
	t.Log(err)
	assert.Equal(t, 3, capErr.Deleted)
	assert.Equal(t, 4, capErr.PreviousFiles, "counted against all 4, not the newest version's own files")
	assert.Contains(t, err.Error(), "full version")
	assert.Contains(t, err.Error(), optIn)
}

// TestRunOneSync_ExpiredCacheFullVersionIsGuarded pins #1639. A write-only
// writer whose cache entry expired uploads a full version that continues the
// dataset (#1454), but the #1450 guard ran against nothing, so a partly
// mounted source became HEAD without the missing files, with or without
// track_deletes, and a later prune deleted their data. The guard now counts
// how many fewer files the scan found than the writer's cycles last found;
// the cycle that saw the share half mounted doesn't move that count.
func TestRunOneSync_ExpiredCacheFullVersionIsGuarded(t *testing.T) {
	for _, trackDeletes := range []bool{true, false} {
		t.Run(map[bool]string{true: "track_deletes", false: "no track_deletes"}[trackDeletes], func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			src, unmount := partlyMountedTree(t)
			p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
			p.trackDeletes = trackDeletes
			_, err := runOneSync(ctx, p)
			require.NoError(t, err)

			unmount()
			touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-time.Hour))
			res, err := runOneSync(ctx, p)
			if trackDeletes {
				var capErr *manifest.DeletionCapError
				require.True(t, errors.As(err, &capErr), "the incremental cycle is refused by the cap: %v", err)
				require.Len(t, deletionTestVersions(t, e, p.prefix), 1)
			} else {
				require.NoError(t, err)
				require.Equal(t, deltaSourceCache, res.DeltaSource)
				require.Len(t, deletionTestVersions(t, e, p.prefix), 2, "the missing files are kept in the dataset")
			}
			before := len(deletionTestVersions(t, e, p.prefix))

			backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
			res, err = runOneSync(ctx, p)
			if res != nil {
				t.Logf("DeltaSource=%s SyncType=%s CacheNote=%q", res.DeltaSource, res.SyncType, res.CacheNote)
			}
			assertFullVersionRefused(t, err, "max_delete_percent")
			vs := deletionTestVersions(t, e, p.prefix)
			if !assert.Len(t, vs, before, "nothing is recorded") {
				t.Logf("HEAD now holds %d file(s)", len(vs[len(vs)-1].Files))
				return
			}

			// The opt-in lets it go ahead, still in the dataset.
			p.maxDeletePercent = 100
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			assert.Equal(t, deltaSourceNone, res.DeltaSource)
			vs = deletionTestVersions(t, e, p.prefix)
			require.Len(t, vs, before+1)
			assert.Equal(t, vs[0].DatasetID, vs[len(vs)-1].DatasetID)
			assert.Len(t, vs[len(vs)-1].Files, 1)
		})
	}
}

// TestRunOneSync_DeletedHeadFullVersionIsGuarded: a write-only writer whose
// cached HEAD was deleted uploads a full version (#1561), which is guarded
// against the count of files the writer's cycles last found (#1639).
func TestRunOneSync_DeletedHeadFullVersionIsGuarded(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src, unmount := partlyMountedTree(t)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceCache, res.DeltaSource)
	head := res.Result.UploadID
	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+head, "--yes", "--region", testRegion)
	require.NoError(t, err, out)

	unmount()
	res, err = runOneSync(ctx, p)
	if res != nil {
		t.Logf("DeltaSource=%s SyncType=%s ParentWarning=%q", res.DeltaSource, res.SyncType, res.ParentWarning)
	}
	assertFullVersionRefused(t, err, "max_delete_percent")
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 1, "nothing is recorded")
}

// TestSync_ForceIsGuarded: `sync --force` uploads a full version that
// continues the dataset (#1454), guarded against the dataset as of the HEAD
// it replaces, its whole chain, not the HEAD's own files (#1639).
func TestSync_ForceIsGuarded(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "force-guard-1639"
	src, unmount := partlyMountedTree(t)
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(5*time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	require.Len(t, deletionTestVersions(t, e, prefix), 2)

	unmount()
	err := e.sync(t, src, prefix, "--force")
	assertFullVersionRefused(t, err, "--max-delete-percent")
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Len(t, deletionTestVersions(t, e, prefix), 2, "nothing is recorded")
	err = e.sync(t, src, prefix, "--force", "--dry-run")
	assertFullVersionRefused(t, err, "--max-delete-percent")

	require.NoError(t, e.sync(t, src, prefix, "--force", "--max-delete-percent", "100"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	assert.Equal(t, vs[0].DatasetID, vs[2].DatasetID)
	assert.Len(t, vs[2].Files, 1)
}
