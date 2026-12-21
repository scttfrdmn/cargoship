//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dataKeysUnder returns the keys stored under upload id's root that aren't
// a manifest's.
func dataKeysUnder(t *testing.T, e *uploadEmulator, prefix, id string) []string {
	t.Helper()
	var keys []string
	for _, k := range e.keysUnder(t, prefix, id) {
		if !isManifestObjectKey(k) {
			keys = append(keys, k)
		}
	}
	return keys
}

// balanceUntilMoved runs `cargoship balance --execute` of upload id, up to
// four times, until one of kept, the data objects under from's root, is
// gone: which chunks a balance moves depends on the shard layout. Each is of
// id made imbalanced, its files in the shards layout gives them
// (reimbalance), so it moves files (#2629). It requires that one moved and
// that from's root still holds one, so #1643 sees from stored.
func balanceUntilMoved(t *testing.T, e *uploadEmulator, prefix, id, from string, kept []string, layout map[string]int) {
	t.Helper()
	var moved []string
	for i := 0; i < 4 && len(moved) == 0; i++ {
		e.reimbalance(t, prefix, id, layout)
		out, err := e.balance(t, prefix, id, nil, "--execute", "--yes", "--threshold", "1")
		require.NoError(t, err, out)
		moved = goneKeys(t, e, prefix, from, kept)
	}
	require.NotEmpty(t, moved, "a balance of %s moved a chunk of %s's", id, from)
	require.Less(t, len(moved), len(kept), "%s's root still holds an object, so #1643 sees it stored", from)
	require.NotEmpty(t, balanceChunks(t, e, prefix, id), "into %s's root", id)
}

// noListingUnder is c, refusing every ListObjectsV2 whose prefix holds
// root.
func noListingUnder(c *s3.Client, root string) *s3.Client {
	deny := middleware.InitializeMiddlewareFunc("noListingUnder", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if l, ok := in.Parameters.(*s3.ListObjectsV2Input); ok && strings.Contains(aws.ToString(l.Prefix), root) {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(deny, middleware.After)
		})
	})
}

// TestRunOneSync_ABalanceBeforeThePruneDoesntHideALaterLoss pins #1847's
// review round 3, the reviewer's repro. v1, as a balance rewrote it, was
// recorded; a balance of v2 a second or more later stored a chunk under v2's
// root, and v2 was recorded with it; a prune then removed both manifests.
// When one of v1's objects was then removed outside CargoShip, the next
// cycle took v2's balance chunk, stored after v1 was recorded and named by
// no cached manifest, for a balance since, reported no changes with no
// warning, and dropped v1 from the record, on a dataset that no longer
// restored. A chunk some record lists was stored when that version was
// recorded, so it is no evidence of a balance since: the loss is seen.
func TestRunOneSync_ABalanceBeforeThePruneDoesntHideALaterLoss(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, v1, _, want, _ := twiceBalancedPrunedWriter(t, e)
	kept := dataKeysUnder(t, e, p.prefix, v1)
	require.NotEmpty(t, kept)

	deleteKeys(t, e, kept[0])
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.False(t, res.NoChanges, "the dataset reads the object that is gone")
	assert.Contains(t, res.ParentWarning, "upload "+v1+", a version this writer found rewritten since it cached it")
	assert.Contains(t, res.ParentWarning, kept[0])
	assert.Contains(t, res.ParentWarning, "its manifest is gone")
	assertFullVersion(t, e, p, 2, want)
}

// keptTwoBalancedWriter is balancedWriter with v1 recorded, v2 adding c.dat
// on it, v3 adding d.dat, a `dataset prune --keep-last 2` that removed v1's
// manifest and compacted v2, and a balance of v2 that moved one of v1's
// chunks into v2's root. The cycle after lists v3's root, as the parent's,
// and v1's, as the recorded version's, but not v2's.
func keptTwoBalancedWriter(t *testing.T, e *uploadEmulator) (p syncRunParams, v1, v2 string, want map[string]string) {
	t.Helper()
	ctx := context.Background()
	p, src, v1, want := balancedWriter(t, e)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges, "the rewrite is built on")
	require.Equal(t, []string{v1}, recordedRewrites(t, p))
	for _, name := range []string{"c.dat", "d.dat"} {
		want[name] = randomText(t, 5<<20+1<<19) // chunked, as v1 is, so prune compacts the chain
		touchFile(t, src, name, want[name], time.Now().Add(-time.Hour))
		res, err = runOneSync(ctx, p)
		require.NoError(t, err)
		require.False(t, res.NoChanges)
		if v2 == "" {
			v2 = res.Result.UploadID
		}
	}
	pruneWriter(t, e, p, 2)
	require.Len(t, deletionTestVersions(t, e, p.prefix), 2)
	kept := dataKeysUnder(t, e, p.prefix, v1)
	require.NotEmpty(t, kept)
	// #2629: the balance moves a.dat and c.dat, and b.dat stays under v1's
	// root.
	balanceUntilMoved(t, e, p.prefix, v2, v1, kept, map[string]int{"a.dat": 0, "b.dat": 1, "c.dat": 0})
	assertDatasetRestores(t, e, p.prefix, want)
	return p, v1, v2, want
}

// TestRunOneSync_ABalanceOfAVersionTheCycleDidntListIsNoLoss (#1847 review
// round 3): the balance chunk that says a balance ran since v1 was recorded
// is under v2's root, which the cycle lists for nothing else, so the check
// lists it.
func TestRunOneSync_ABalanceOfAVersionTheCycleDidntListIsNoLoss(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, v1, _, want := keptTwoBalancedWriter(t, e)

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	assert.True(t, res.NoChanges, "nothing is lost: a balance moved the chunk")
	assert.NotContains(t, res.ParentWarning, "upload "+v1)
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 2, "no full version")
	assertDatasetRestores(t, e, p.prefix, want)
}

// TestRunOneSync_ARootThatCantBeListedForABalanceFailsTheCycle (#1847 review
// round 3): when the root a balance since may have stored its chunk under
// can't be listed, the cycle can't tell a move from a loss, so it fails
// with the error, as a recorded version whose root can't be listed does,
// rather than guessing either way.
func TestRunOneSync_ARootThatCantBeListedForABalanceFailsTheCycle(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, v1, v2, _ := keptTwoBalancedWriter(t, e)

	p.s3Client = noListingUnder(p.s3Client, "/uploads/"+v2+"/")
	res, err := runOneSync(ctx, p)
	if res != nil {
		t.Logf("parent warning: %s", res.ParentWarning)
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "check upload "+v1+", which this writer found rewritten")
	assert.Contains(t, err.Error(), "AccessDenied")
	assert.Equal(t, []string{v1}, recordedRewrites(t, p), "the record is kept")
}

// TestRunOneSync_ABalanceChunkUnderADeletionOnlyHeadIsNoLoss (#1847 review
// round 3): the head the cache records, v3, only deleted c.dat, so the
// cached dataset names nothing under v3's root, and readUploads leaves it
// out. A balance chunk stored there since v1 was recorded is evidence of a
// balance since all the same, so the head's own root is always checked. No
// current command stores one there: `cargoship balance --execute` of a
// deletion-only version, compacted or not, finds no shards to balance. The
// test plants one, as an interrupted older tool might leave, and removes
// the v1 object such a balance would have vacated.
func TestRunOneSync_ABalanceChunkUnderADeletionOnlyHeadIsNoLoss(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	p, src, v1, want := balancedWriter(t, e)
	p.trackDeletes = true
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.True(t, res.NoChanges, "the rewrite is built on")
	want["c.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	require.NoError(t, os.Remove(filepath.Join(src, "c.dat")))
	delete(want, "c.dat")
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	v3 := res.Result.UploadID
	require.Empty(t, dataKeysUnder(t, e, p.prefix, v3), "v3 only deletes")
	pruneWriter(t, e, p, 1)
	require.Len(t, deletionTestVersions(t, e, p.prefix), 1)
	assertDatasetRestores(t, e, p.prefix, want)
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	require.True(t, res.NoChanges, "nothing is lost yet")

	kept := dataKeysUnder(t, e, p.prefix, v1)
	require.Len(t, kept, 2, "v1's root holds a.dat's chunk and b.dat's")
	nextListedSecond(t)
	e.putObject(t, p.prefix+"/uploads/"+v3+"/shard-0/chunk-rebalance-1.tar.zst",
		"cargoship-test 1847: a balance chunk under a deletion-only head")
	deleteKeys(t, e, kept[0])

	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	assert.True(t, res.NoChanges, "a balance since may have moved the chunk")
	assert.NotContains(t, res.ParentWarning, "upload "+v1)
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 1, "no full version")
	assert.NotContains(t, recordedRewrites(t, p), v1, "v1 is left to #1643's rule")
}
