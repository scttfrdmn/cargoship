//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// chainLinkDataset2012 runs three cycles of a write-only writer on its
// manifest cache: v1 stores a.txt and b.txt, v2 a.txt changed, and v3 a.txt
// changed again. So the dataset reads nothing of v2, but a restore of v3
// still reads v2's manifest, a link of its chain. The writer's role is c, or
// one that can't read its manifests when c is nil. It returns the cycle's
// params, the source and the three versions.
func chainLinkDataset2012(t *testing.T, e *uploadEmulator, c *s3.Client) (syncRunParams, string, []*manifest.Manifest) {
	t.Helper()
	ctx := context.Background()
	if c == nil {
		c = fleetRoleS3(e.s3, "writers/w1", nil)
	}
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, c)
	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-3*time.Hour))
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test a, v3\n", time.Now().Add(-2*time.Hour))
	third, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceCache, third.DeltaSource, "the writer must cycle on its manifest cache")
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 3)
	require.Equal(t, vs[1].UploadID, vs[2].PreviousManifestID, "v3 must chain through v2")
	return p, src, vs
}

// TestRunOneSync_CachedChainWithDeletedLinkGivesAFullVersion pins #2012, the
// gap #1643 item 2 left. A write-only writer's cycle looked for the uploads
// whose objects the cached dataset reads, but not for the versions its chain
// runs through. So after an operator deleted a version a later one all
// replaced, with `delete --allow-dependents`, the cycle reported no changes,
// and the next version chained to a dataset whose restore fails to fetch the
// deleted manifest, while the heartbeat said nothing. The cache entry records
// the chain, so the cycle now finds the link gone and uploads a full version
// in the same dataset.
func TestRunOneSync_CachedChainWithDeletedLinkGivesAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, vs := chainLinkDataset2012(t, e, nil)
	ds, head, v2 := vs[0].DatasetID, vs[2], vs[1].UploadID

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+v2, "--yes", "--allow-dependents",
		"--region", testRegion)
	require.NoError(t, err, out)

	// No change in the source, but the dataset as cached doesn't restore.
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges, "the dataset as cached chains through %s, which was deleted", v2)
	assert.Contains(t, res.ParentWarning, v2)
	// #2016 review, item 4: a balance this writer didn't record, then a
	// prune, leaves the same listing as a delete.
	assert.Contains(t, res.ParentWarning, "no compaction this writer can tell from a listing explains it")
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 3)
	full := vs[2]
	assert.Empty(t, full.PreviousManifestID, "the new version must not chain to the broken one (%s)", head.UploadID)
	assert.Equal(t, manifest.SyncTypeFull, full.SyncType)
	assert.Equal(t, ds, full.DatasetID, "it stays in the dataset")
	assert.Equal(t, head.VersionOrdinal+1, full.VersionOrdinal)
	assert.Len(t, full.Files, 2, "every file is uploaded again")
	assertDatasetRestores(t, e, p.prefix, map[string]string{"a.txt": "cargoship-test a, v3\n", "b.txt": "cargoship-test b\n"})

	// A change after it builds on the full version, with no warning.
	touchFile(t, src, "b.txt", "cargoship-test b, v5\n", time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.False(t, res.NoChanges)
	assert.Empty(t, res.ParentWarning)
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 4)
	assert.Equal(t, full.UploadID, vs[3].PreviousManifestID)
	assertDatasetRestores(t, e, p.prefix, map[string]string{"a.txt": "cargoship-test a, v3\n", "b.txt": "cargoship-test b, v5\n"})
}

// TestRunOneSync_CachedChainCompactedByPruneBuildsOn pins the other side of
// #2012: a `dataset prune` that compacts the version the cache builds on
// removes the manifests of the versions before it, and the whole of v2,
// which the dataset no longer reads. That is no delete: the compacted
// version builds on nothing, and the dataset restores. The cycle must not
// take the links the prune removed for deleted ones, and must go on building
// on the compacted version.
func TestRunOneSync_CachedChainCompactedByPruneBuildsOn(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, vs := chainLinkDataset2012(t, e, nil)
	ds, head := vs[0].DatasetID, vs[2]

	url := "s3://" + e.bucket + "/" + p.prefix
	out, err := runOut(t, NewDatasetCmd(), "prune", url, "--dataset-id", ds, "--keep-last", "1", "--force",
		"--region", testRegion)
	require.NoError(t, err, out)
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 1, "the prune keeps only v3:\n%s", out)
	require.Empty(t, vs[0].PreviousManifestID, "the prune compacts v3:\n%s", out)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, res.NoChanges, "the compacted dataset restores, and the source hasn't changed")
	assert.Empty(t, res.ParentWarning)

	touchFile(t, src, "b.txt", "cargoship-test b, v5\n", time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.False(t, res.NoChanges)
	assert.Empty(t, res.ParentWarning)
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	assert.Equal(t, head.UploadID, vs[1].PreviousManifestID, "the cycle builds on the compacted version")
	assert.Equal(t, manifest.SyncTypeIncremental, vs[1].SyncType)
	assertDatasetRestores(t, e, p.prefix, map[string]string{"a.txt": "cargoship-test a, v3\n", "b.txt": "cargoship-test b, v5\n"})
}

// countingListings is c with each listing a cycle makes through it counted
// in n, including those c's role denies.
func countingListings(c *s3.Client, n *atomic.Int64) *s3.Client {
	count := middleware.InitializeMiddlewareFunc("countListings2012", func(ctx context.Context,
		in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if _, ok := in.Parameters.(*s3.ListObjectsV2Input); ok {
			n.Add(1)
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(count, middleware.Before)
		})
	})
}

// entryCachedAt returns the time p's manifest cache entry records it was
// cached.
func entryCachedAt(t *testing.T, p syncRunParams) time.Time {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(p.manifestCache.Dir(), "*.json"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	raw, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	var entry struct {
		CachedAt time.Time `json:"cached_at"`
	}
	require.NoError(t, json.Unmarshal(raw, &entry))
	require.False(t, entry.CachedAt.IsZero())
	return entry.CachedAt
}

// TestRunOneSync_TheCycleAfterAPruneCostsNoMore pins #2016's review, item 1.
// Once a `dataset prune` compacted the version the cache builds on, every
// cycle found the versions it removed gone from the chain the entry records,
// and listed the compacted version to tell the prune from a delete: two
// listings more a cycle, for good, since a change cycle extends the chain the
// entry records and saves it again. The cycle that finds the compaction now
// records the chain as the prune left it, keeping the time the entry was
// cached, so it still expires on time, and the cycles after it list what one
// did before the prune. Listings are counted: the cycle also tries to read
// each manifest stored, which this role is denied, and the prune leaves fewer.
func TestRunOneSync_TheCycleAfterAPruneCostsNoMore(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, vs := chainLinkDataset2012(t, e, nil)
	ds, head := vs[0].DatasetID, vs[2].UploadID
	var n atomic.Int64
	p.s3Client = countingListings(p.s3Client, &n)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges)
	before := n.Load()

	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+p.prefix, "--dataset-id", ds, "--keep-last", "1",
		"--force", "--region", testRegion)
	require.NoError(t, err, out)
	cachedAt := entryCachedAt(t, p)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, res.NoChanges)
	assert.Empty(t, res.ParentWarning)
	assert.Equal(t, []string{head}, entryChain(t, p), "the chain as the prune left it is recorded")
	assert.True(t, entryCachedAt(t, p).Equal(cachedAt), "and the entry isn't cached again: it expires on time")

	n.Store(0)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.True(t, res.NoChanges)
	assert.Empty(t, res.ParentWarning)
	assert.Equal(t, before, n.Load(), "a cycle after the prune lists what one before it did")
}

// TestRunOneSync_AChainlessEntryReadsItsChainOnce pins #2016's review, item
// 2. An entry written before v0.52.0 records no chain, and a cycle that
// extends it records none either, so #2012's check never ran for it, and a
// deleted version its chain runs through went unseen. A writer that can read
// its manifests now reads the chain once, as a restore reads it, and records
// it, keeping the time the entry was cached. A version whose manifest it
// doesn't find is gone, and the cycle uploads a full version, as for an
// entry that records its chain.
func TestRunOneSync_AChainlessEntryReadsItsChainOnce(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		name := "whole"
		if deleted {
			name = "a link deleted"
		}
		t.Run(name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			p, _, vs := chainLinkDataset2012(t, e, manifestReadRole(e.s3, "writers/w1"))
			dropEntryChain(t, p)
			cachedAt := entryCachedAt(t, p)
			v2 := vs[1].UploadID
			if deleted {
				out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+v2, "--yes",
					"--allow-dependents", "--region", testRegion)
				require.NoError(t, err, out)
			}

			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			if !deleted {
				assert.True(t, res.NoChanges)
				assert.Empty(t, res.ParentWarning)
				assert.Equal(t, []string{vs[2].UploadID, v2, vs[0].UploadID}, entryChain(t, p), "the chain read is recorded")
				assert.True(t, entryCachedAt(t, p).Equal(cachedAt), "and the entry isn't cached again")
				return
			}
			require.False(t, res.NoChanges, "the dataset as cached chains through %s, which was deleted", v2)
			assert.Contains(t, res.ParentWarning, v2)
			vs = deletionTestVersions(t, e, p.prefix)
			require.Len(t, vs, 3)
			full := vs[2]
			assert.Empty(t, full.PreviousManifestID)
			assert.Equal(t, manifest.SyncTypeFull, full.SyncType)
			assertDatasetRestores(t, e, p.prefix, map[string]string{"a.txt": "cargoship-test a, v3\n", "b.txt": "cargoship-test b\n"})
		})
	}
}

// TestRunOneSync_AChainlessEntryItCantReadNotesEveryCycle pins the rest of
// item 2, as #2012 issuecomment-7508452904 decided it: a writer that can't
// read its manifests can't find the chain of an entry that records none,
// and every entry a release before v0.52.0 wrote is one. Every cycle builds
// on the entry, as before, and leaves the heartbeat a note, not a warning,
// so the writer stays healthy: a deleted version the chain runs through
// isn't seen until the entry expires, on the date the note gives, and the
// note names the full version that records the chain now.
func TestRunOneSync_AChainlessEntryItCantReadNotesEveryCycle(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, vs := chainLinkDataset2012(t, e, nil)
	dropEntryChain(t, p)
	expires := entryCachedAt(t, p).Add(manifestcache.DefaultMaxAge).UTC().Format("2006-01-02")
	for cycle := 1; cycle <= 2; cycle++ {
		if cycle == 2 {
			touchFile(t, src, "b.txt", "cargoship-test b, v5\n", time.Now().Add(-time.Hour))
		}
		res, err := runOneSync(ctx, p)
		require.NoError(t, err)
		assert.Equal(t, cycle == 1, res.NoChanges)
		assert.Empty(t, res.ParentWarning, "cycle %d: a note, not a warning", cycle)
		assert.Empty(t, entryChain(t, p), "cycle %d", cycle)

		// What the heartbeat carries, as fleet status reads it.
		var ss fleet.SourceStatus
		recordCycleResult(&ss, res, time.Now())
		assert.True(t, ss.OK, "cycle %d", cycle)
		assert.Empty(t, ss.Warning, "cycle %d", cycle)
		assert.True(t, fleet.WriterStatus{Sources: []fleet.SourceStatus{ss}}.Healthy(), "cycle %d", cycle)
		raw, err := json.Marshal(ss)
		require.NoError(t, err)
		var heartbeat struct {
			Note string `json:"note"`
		}
		require.NoError(t, json.Unmarshal(raw, &heartbeat))
		for _, s := range []string{"written before v0.52.0", "records no chain", "expires on " + expires, "sync --force"} {
			assert.Contains(t, heartbeat.Note, s, "cycle %d: the heartbeat's note", cycle)
		}
	}
	vs2 := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs2, 4)
	assert.Equal(t, vs[2].UploadID, vs2[3].PreviousManifestID, "it builds on the entry")
}

// noVersionRootListing is c with each "/"-delimited listing of a version's
// root, uploads/<id>/, denied, as a hand-written policy may deny it while it
// grants the listing of uploads/ itself.
func noVersionRootListing(c *s3.Client) *s3.Client {
	deny := middleware.InitializeMiddlewareFunc("noVersionRootListing", func(ctx context.Context,
		in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if l, ok := in.Parameters.(*s3.ListObjectsV2Input); ok && aws.ToString(l.Delimiter) == "/" {
			if _, id, ok := strings.Cut(aws.ToString(l.Prefix), "uploads/"); ok && id != "" {
				return middleware.InitializeOutput{}, middleware.Metadata{},
					&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
			}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(deny, middleware.After)
		})
	})
}

// TestRunOneSync_ADeniedChainListingStillSeesADeletedVersion pins #2016's
// review, item 5. #2012's listing of the versions of the chain came back
// denied together with the versions #1643 found deleted, and the cycle took
// the denial first: it warned, and chained to a version the dataset reads
// files from that was deleted. A denial of that listing now leaves #1643's
// finding standing, and the cycle uploads a full version.
func TestRunOneSync_ADeniedChainListingStillSeesADeletedVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, _, vs := chainLinkDataset2012(t, e, nil)
	v1, v2 := vs[0].UploadID, vs[1].UploadID
	for _, id := range []string{v2, v1} {
		// v1 is the last version to hold b.txt's data (#1891).
		out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+id, "--yes", "--allow-dependents",
			"--allow-dropping-files", "--region", testRegion)
		require.NoError(t, err, out)
	}
	p.s3Client = noVersionRootListing(p.s3Client)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges, "the dataset reads b.txt from %s, which was deleted", v1)
	assert.Contains(t, res.ParentWarning, v1)
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	assert.Empty(t, vs[1].PreviousManifestID, "the new version must not chain to the broken one")
	assert.Equal(t, manifest.SyncTypeFull, vs[1].SyncType)
	assert.Len(t, vs[1].Files, 2, "every file is uploaded again")
}
