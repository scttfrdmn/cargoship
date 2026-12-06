//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// tenFileTree is a source of f0.txt … f9.txt.
func tenFileTree(t *testing.T) string {
	t.Helper()
	files := make(map[string]string, 10)
	for i := range 10 {
		files[fmt.Sprintf("f%d.txt", i)] = fmt.Sprintf("cargoship-test %d\n", i)
	}
	return writeSourceTree(t, files)
}

// removeFiles deletes f<from>.txt … f<to-1>.txt from src.
func removeFiles(t *testing.T, src string, from, to int) {
	t.Helper()
	for i := from; i < to; i++ {
		require.NoError(t, os.Remove(filepath.Join(src, fmt.Sprintf("f%d.txt", i))))
	}
}

// TestRunOneSync_DropFolderFullVersionIsNotRefused pins #1639's review. A
// writer that doesn't track deletes (the default: the compose.yaml `ghostship
// init` writes doesn't pass --track-deletes) keeps every path it ever saw in
// its dataset. The full version it uploads when its cache entry expires was
// guarded against that dataset, so a drop folder whose files came and went
// was refused at every expiry, and its backups stopped. It is guarded
// against what the writer's own cycles found instead: the anchor of its
// record, which a folder that churns within the cap of it stays within
// (#1639 round 3).
func TestRunOneSync_DropFolderFullVersionIsNotRefused(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)

	// The folder loses 3 files, then 2 more as 1 arrives: 6 files, within
	// the cap of the 10 the full version found, while the dataset holds 11.
	removeFiles(t, src, 0, 3)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges, "without track_deletes a deletion records nothing")
	removeFiles(t, src, 3, 5)
	addFiles(t, src, 10, 11)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Empty(t, heartbeatWarning(res))

	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err, "the folder churned within the cap: the full version is not refused")
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 3)
	assert.Equal(t, vs[0].DatasetID, vs[2].DatasetID)
	assert.Len(t, vs[2].Files, 6)
}

// TestRunOneSync_HalfMountedShareKeepsTheLastScan pins #1639's review. With
// track_deletes off, a cycle on a half-mounted share records no deletions
// and isn't refused. Had it moved the count the next full version is checked
// against, the full version at expiry would pass and drop the missing files.
// A cycle moves that count only within the cap of it, so the drop keeps the
// old count, the heartbeat warns at once rather than 30 days later, and the
// full version at expiry is refused, naming the count's file, until that file
// is deleted as the refusal says.
func TestRunOneSync_HalfMountedShareKeepsTheLastScan(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)

	removeFiles(t, src, 0, 6) // 4 of the 10 left
	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "an incremental cycle without track_deletes isn't refused")
	ss := &fleet.SourceStatus{}
	recordCycleResult(ss, res, time.Now())
	t.Logf("heartbeat warning: %s", ss.Warning)
	assert.Contains(t, ss.Warning, "found 4 files, 6 fewer than the 10", "the heartbeat warns on this cycle")

	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
	_, err = runOneSync(ctx, p)
	require.Error(t, err, "the full version at expiry must not drop the 6 missing files")
	t.Log(err)
	assert.Contains(t, err.Error(), "max_delete_percent")
	assert.Contains(t, err.Error(), p.manifestCache.Dir(), "it names the file that records the count")
	require.Len(t, deletionTestVersions(t, e, p.prefix), 1, "nothing is recorded")

	// The files are really gone: the one-shot reset the refusal names.
	entries, err := filepath.Glob(filepath.Join(p.manifestCache.Dir(), "*.lastscan"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.NoError(t, os.Remove(entries[0]))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	assert.Len(t, vs[1].Files, 4)
}
