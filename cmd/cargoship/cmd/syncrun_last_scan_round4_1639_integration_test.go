//go:build integration

package cmd

import (
	"context"
	"os"
	"path"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// onManifestWrite returns client calling hook just before each write of a
// version's final manifest: the moment the version is stored.
func onManifestWrite(client *s3.Client, hook func()) *s3.Client {
	mw := middleware.InitializeMiddlewareFunc("cargoship-test-manifest-write", func(ctx context.Context,
		in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if put, ok := in.Parameters.(*s3.PutObjectInput); ok && isFinalManifestName(path.Base(aws.ToString(put.Key))) {
			hook()
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(client.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(mw, middleware.After)
		})
	})
}

// TestRunOneSync_RecordedDeletionsLowerTheAnchor pins #1639's round-4
// review. With track_deletes, a cycle records its deletions, and Check
// accepts each step within the cap of the version before it: 10, then 4
// deleted (40%), then 2 more (33% of 6). The dataset then holds exactly 4
// files, so a full version of 4 leaves nothing out. The anchor stayed at 10,
// so every cycle warned and the full version at expiry was refused, and
// every cycle after failed. Recorded deletions lower the anchor.
func TestRunOneSync_RecordedDeletionsLowerTheAnchor(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	p.trackDeletes = true
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)

	for _, drop := range [][2]int{{0, 4}, {4, 6}} {
		removeFiles(t, src, drop[0], drop[1])
		res, err := runOneSync(ctx, p)
		require.NoError(t, err, "each step is within the cap of the version before it")
		require.Len(t, res.Delta.Deleted, drop[1]-drop[0], "the deletions are recorded")
		assert.Empty(t, heartbeatWarning(res), "the dataset holds what the scan found: nothing is missing")
	}

	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "a full version of the 4 files the dataset holds leaves nothing out")
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	vs := deletionTestVersions(t, e, p.prefix)
	assert.Len(t, vs[len(vs)-1].Files, 4)
}

// TestRunOneSync_AnchorRiseSurvivesACrashAfterTheWrite pins #1639's round-4
// review. The record moved only at the end of a cycle, after the version was
// stored and cached, so an agent that died in between lost the rise: v2 holds
// 30 files, the record still says 10, and once the mount loses the 20 new
// files the full version at expiry of 10 passes and drops them. The anchor
// rises before the version is written.
func TestRunOneSync_AnchorRiseSurvivesACrashAfterTheWrite(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	var p syncRunParams
	var atWrite []byte
	p = fleetCycleParams(t, e, src, onManifestWrite(fleetRoleS3(e.s3, "writers/w1", nil), func() {
		atWrite, _ = os.ReadFile(p.manifestCache.LastScanPath(cacheKeyFor(p)))
	}))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	addFiles(t, src, 10, 30)
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.NotNil(t, atWrite, "v2 was written")

	// The agent died just after it wrote v2: the record is as it was then.
	require.NoError(t, os.WriteFile(p.manifestCache.LastScanPath(cacheKeyFor(p)), atWrite, 0o600))
	removeFiles(t, src, 10, 30) // the mount loses the 20 new files
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Contains(t, heartbeatWarning(res), "found 10 files, 20 fewer than the 30")

	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
	_, err = runOneSync(ctx, p)
	require.Error(t, err, "the full version at expiry must not drop the 20 files v2 holds")
	t.Log(err)
	assert.Contains(t, err.Error(), "20 fewer than the 30")
}

// TestWriterScan_TwoAgentsKeepTheRise pins #1639's round-4 review. Two
// agents sharing one cache dir each load the record, 10. A records 30, then
// B records 10 from the record it loaded, and A's rise was lost. A record is
// written from the record on disk, under a lock.
func TestWriterScan_TwoAgentsKeepTheRise(t *testing.T) {
	p := writerScanParams(t)
	g := manifest.DeletionGuard{}
	(&syncRunResult{}).recordScan(loadWriterScan(p), g, p.sourcePath, 10, true, 0, time.Now())
	a, b := loadWriterScan(p), loadWriterScan(p)
	(&syncRunResult{}).recordScan(a, g, p.sourcePath, 30, false, 0, time.Now())
	(&syncRunResult{}).recordScan(b, g, p.sourcePath, 10, false, 0, time.Now())

	ls, ok, err := p.manifestCache.LoadLastScan(cacheKeyFor(p))
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 30, ls.Anchor, "B wrote over A's rise")
	assert.Error(t, loadWriterScan(p).checkFull(g, p.sourcePath, 10), "a full version of 10 drops 20 of the 30")
}

// TestWriterScan_ConcurrentCyclesKeepTheMost: cycles that load the record
// together and record at once leave the most any of them found (#1639
// round 4).
func TestWriterScan_ConcurrentCyclesKeepTheMost(t *testing.T) {
	p := writerScanParams(t)
	g := manifest.DeletionGuard{MaxDeletePercent: 100}
	(&syncRunResult{}).recordScan(loadWriterScan(p), g, p.sourcePath, 1, true, 0, time.Now())
	start := make(chan struct{})
	var wg sync.WaitGroup
	for n := 2; n <= 41; n++ {
		ws := loadWriterScan(p)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			(&syncRunResult{}).recordScan(ws, g, p.sourcePath, n, false, 0, time.Now())
		}()
	}
	close(start)
	wg.Wait()
	ls, ok, err := p.manifestCache.LoadLastScan(cacheKeyFor(p))
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 41, ls.Anchor)
}

// TestRunOneSync_ReadableWriterDoesNotWarnOfARefusalThatNeverComes pins
// #1639's round-4 review. A writer that reads its manifests from S3 never
// uploads the full version a cache-path writer does at expiry, yet its
// heartbeat said, every cycle, that the version "is refused until the files
// are back". Only a cache-path cycle warns.
func TestRunOneSync_ReadableWriterDoesNotWarnOfARefusalThatNeverComes(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	p := fleetCycleParams(t, e, src, e.s3)
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	removeFiles(t, src, 0, 6)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Equal(t, deltaSourceS3, res.DeltaSource)
	assert.Empty(t, heartbeatWarning(res))
}

// TestRunOneSync_FullVersionResetsTheAnchor: a full version that goes ahead
// resets the anchor to its count, end to end (#1639 round 4). 10, then 6 (a
// drop within the cap), then the full version at expiry of 6. A drop to 4
// is then within the cap of 6, though not of 10.
func TestRunOneSync_FullVersionResetsTheAnchor(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	removeFiles(t, src, 0, 4)
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, manifest.SyncTypeFull, res.SyncType)

	removeFiles(t, src, 4, 6)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Empty(t, heartbeatWarning(res), "4 is within the cap of 6, the anchor the full version set")
	backdateCacheEntry(t, p.manifestCache, manifestcache.DefaultMaxAge+24*time.Hour)
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
}

// TestRunOneSync_DryRunDoesNotMoveTheRecord: a dry run records nothing, a
// drop or a rise (#1639 round 4).
func TestRunOneSync_DryRunDoesNotMoveTheRecord(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := tenFileTree(t)
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	record := p.manifestCache.LastScanPath(cacheKeyFor(p))
	before, err := os.ReadFile(record)
	require.NoError(t, err)

	dry := p
	dry.dryRun = true
	removeFiles(t, src, 0, 4)
	res, err := runOneSync(ctx, dry)
	require.NoError(t, err)
	require.True(t, res.NoChanges)
	addFiles(t, src, 10, 40)
	_, err = runOneSync(ctx, dry)
	require.NoError(t, err)
	after, err := os.ReadFile(record)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
}
