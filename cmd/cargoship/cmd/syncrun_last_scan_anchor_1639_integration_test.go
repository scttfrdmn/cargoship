//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// heartbeatWarning is the warning recordCycleResult puts in the heartbeat
// for res.
func heartbeatWarning(res *syncRunResult) string {
	ss := &fleet.SourceStatus{}
	recordCycleResult(ss, res, time.Now())
	return ss.Warning
}

// addFiles writes f<from>.txt … f<to-1>.txt to src.
func addFiles(t *testing.T, src string, from, to int) {
	t.Helper()
	for i := from; i < to; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%d.txt", i)),
			[]byte(fmt.Sprintf("cargoship-test %d\n", i)), 0o600))
	}
}

// TestRunOneSync_LastScanIsAnchored pins #1639's round-3 review. Each cycle
// moved the count it records within the cap of the count before it, so a
// share that lost its files in steps, 10 → 6 → 3, each within 50% of the
// last, ended at 3 with no warning, and the full version at expiry passed and
// dropped 7 files. The count is anchored now, at the last full version or the
// most any cycle found since. A cycle moves the record only within the cap of
// the anchor, and a bigger drop from it warns on every cycle and keeps the
// full version refused.
func TestRunOneSync_LastScanIsAnchored(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)

	removeFiles(t, src, 0, 4) // 6 of the 10 left: within the cap
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Empty(t, heartbeatWarning(res), "6 of 10 is within the cap")

	removeFiles(t, src, 4, 7) // 3 left: within the cap of 6, not of 10
	for cycle := range 2 {
		res, err := runOneSync(ctx, p)
		require.NoError(t, err, "an incremental cycle without track_deletes isn't refused")
		w := heartbeatWarning(res)
		t.Logf("cycle %d: %s", cycle, w)
		assert.Contains(t, w, "found 3 files, 7 fewer than the 10", "cycle %d warns: the drop is from the anchor", cycle)
	}

	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
	_, err = runOneSync(ctx, p)
	require.Error(t, err, "the full version at expiry must not drop the 7 files the share lost in steps")
	t.Log(err)
	assert.Contains(t, err.Error(), "7 fewer than the 10")
	require.Len(t, deletionTestVersions(t, e, p.prefix), 1, "nothing is recorded")
}

// TestRunOneSync_LastScanAnchorRisesWithTheSource: a source that grows, and
// then loses most of what it gained, has dropped from the most the writer's
// cycles found, not from the smaller count of the full version before it. A
// fixed anchor would let 10 → 30 → 10 pass at expiry and drop 20 files.
func TestRunOneSync_LastScanAnchorRisesWithTheSource(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	addFiles(t, src, 10, 30)
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)

	removeFiles(t, src, 0, 20) // 10 of the 30 left
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Contains(t, heartbeatWarning(res), "found 10 files, 20 fewer than the 30")
	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
	_, err = runOneSync(ctx, p)
	require.Error(t, err, "the full version must not drop the 20 files")
	assert.Contains(t, err.Error(), "20 fewer than the 30")
}

// TestRunOneSync_AllowedEmptyScanKeepsTheLastScan pins #1639's round-3
// review. With allow_empty_source: true an empty scan goes ahead, and it
// recorded 0. Every later count was then within the cap of 0, so a half
// mount after it, 10 → 0 → 4, passed the full version at expiry. An allowed
// empty scan never moves the record.
func TestRunOneSync_AllowedEmptyScanKeepsTheLastScan(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.allowEmptySource = true
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)

	removeFiles(t, src, 0, 10)
	_, err = runOneSync(ctx, p)
	require.NoError(t, err, "allow_empty_source lets the empty cycle go ahead")
	addFiles(t, src, 0, 4)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Contains(t, heartbeatWarning(res), "found 4 files, 6 fewer than the 10", "the record is still 10")

	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
	_, err = runOneSync(ctx, p)
	require.Error(t, err, "the full version at expiry must not drop the 6 files")
	t.Log(err)
}

// TestRunOneSync_LastScanWithNoCountIsUnusable pins #1639's round-3 review. A
// record with no files field loaded as a valid count of 0, which every scan
// is within the cap of, so the full version passed. It is unusable now: no
// record, with a heartbeat warning.
func TestRunOneSync_LastScanWithNoCountIsUnusable(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	key := cacheKeyFor(p)
	at := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	raw, err := json.Marshal(struct {
		Key      manifestcache.Key `json:"key"`
		At       time.Time         `json:"at"`
		Anchor   int               `json:"anchor"`
		AnchorAt time.Time         `json:"anchor_at"`
	}{key, at, 10, at})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(p.manifestCache.LastScanPath(key), raw, 0o600))

	_, ok, err := p.manifestCache.LoadLastScan(key)
	assert.False(t, ok)
	require.Error(t, err, "a record with no count is unusable, not a count of 0")
	t.Log(err)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Contains(t, heartbeatWarning(res), "can't be used", "the heartbeat says so")
}

// TestRunOneSync_LastScanResetNamesTheComposeCommand pins #1639's round-3
// review. The refusal said to delete the record "on the writer host", but in
// the container `ghostship init`'s compose.yaml runs, the path it names is in
// the container's cargoship-state volume. It names the `docker compose exec
// ghostship rm` form, and the plain form for an agent run without compose.
func TestRunOneSync_LastScanResetNamesTheComposeCommand(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	removeFiles(t, src, 0, 6)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	record := p.manifestCache.LastScanPath(cacheKeyFor(p))
	w := heartbeatWarning(res)
	assert.Contains(t, w, "`docker compose exec ghostship rm '"+record+"'`")
	assert.Contains(t, w, "`rm '"+record+"'` on a host")

	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
	_, err = runOneSync(ctx, p)
	require.Error(t, err)
	t.Log(err)
	assert.Contains(t, err.Error(), "`docker compose exec ghostship rm '"+record+"'`")
	assert.Contains(t, err.Error(), "`rm '"+record+"'` on a host")
}
