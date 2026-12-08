//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// prunedOf returns the versions p's manifest cache entry records pruned.
func prunedOf(t *testing.T, p syncRunParams) []string {
	t.Helper()
	_, rec, err := p.manifestCache.LoadRecorded(cacheKeyFor(p), 0)
	require.NoError(t, err)
	return rec.Pruned
}

// addFile adds name to src, with new content, and runs a cycle that stores
// it as a new version, which saves the entry.
func addFile(t *testing.T, p syncRunParams, src, name string, want map[string]string) string {
	t.Helper()
	want[name] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, name, want[name], time.Now().Add(-time.Hour))
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	return res.Result.UploadID
}

// selfCopy copies key onto itself with no metadata, as a write of the same
// bytes, so S3 lists it as written now. Of a `.pre-compact.bak`, it drops
// the record that its compaction is checked (compactionMetaKey).
func selfCopy(t *testing.T, e *uploadEmulator, key string) {
	t.Helper()
	_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		CopySource: aws.String(e.bucket + "/" + key), MetadataDirective: types.MetadataDirectiveReplace,
		Metadata: map[string]string{}})
	require.NoError(t, err)
}

// pendingWindow leaves upload v2's root as a compaction whose check isn't
// recorded on its backup leaves it, with an interrupted balance's chunk in
// the window (#1976 review rounds 3 and 4): its `.pre-compact.bak` lists
// first, then a chunk-rebalance-* chunk no manifest names, then v2's
// manifest. withBackup copies v2's manifest to the backup first, as a
// compaction stores it; otherwise the backup a prune left is stored again.
func pendingWindow(t *testing.T, e *uploadEmulator, p syncRunParams, v2 string, withBackup bool) {
	t.Helper()
	key := manifest.UploadKey(p.prefix, v2, manifest.ManifestFileNameGZ)
	nextListedSecond(t)
	if withBackup {
		_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
			CopySource: aws.String(e.bucket + "/" + key), Key: aws.String(key + preCompactBackupSuffix)})
		require.NoError(t, err)
	} else {
		selfCopy(t, e, key+preCompactBackupSuffix)
	}
	nextListedSecond(t)
	e.putObject(t, p.prefix+"/uploads/"+v2+"/shard-1/chunk-rebalance-9.tar.zst", "cargoship-test 1984 orphan")
	nextListedSecond(t)
	selfCopy(t, e, key) // the compaction's manifest write
}

// quietCycle runs a cycle with nothing to upload.
func quietCycle(t *testing.T, p syncRunParams) {
	t.Helper()
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	require.True(t, res.NoChanges)
	require.Empty(t, res.ParentWarning)
}

// compactedUnreadWriter is #1976 review L1's sequence. v3 replaced b.dat
// again, so the dataset reads nothing of v2's own, and a `dataset prune
// --keep-last 2` removed v1's manifest and compacted v2, which still names
// a.dat's chunk under v1. cycleBetween runs a cycle with nothing to upload
// after the prune, which records v1 pruned (#1984). A balance of v2 then
// moves that chunk into v2's root, so v1's root is empty, and the balance's
// chunk is under a root the cached dataset doesn't read.
func compactedUnreadWriter(t *testing.T, e *uploadEmulator, cycleBetween bool) (p syncRunParams, v1, v2 string,
	want map[string]string) {
	t.Helper()
	ctx := context.Background()
	p, src, v1, v2, want := twoVersionsWriter1976(t, e)
	want["b.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	pruneWriter(t, e, p, 2)
	require.Len(t, deletionTestVersions(t, e, p.prefix), 2)
	if cycleBetween {
		quietCycle(t, p)
		require.Equal(t, []string{v1}, prunedOf(t, p), "the cycle after the prune records v1 pruned")
	}
	nextListedSecond(t) // the balance's chunks list after v2's backup
	for i := 0; i < 4 && len(e.keysUnder(t, p.prefix, v1)) > 0; i++ {
		out, err := e.balance(t, p.prefix, v2, nil, "--execute", "--yes", "--threshold", "1")
		require.NoError(t, err, out)
	}
	require.Empty(t, e.keysUnder(t, p.prefix, v1), "a balance of v2 moved v1's last chunk into v2's root")
	assertDatasetRestores(t, e, p.prefix, want)
	return p, v1, v2, want
}

// TestRunOneSync_ABalanceThenADeleteOfAVersionWithItsManifestIsADelete pins
// #1984, the issue's residual. In a dataset a `dataset prune` compacted, a
// finished `cargoship balance --execute` of a version the dataset reads,
// after the entry was saved, and then a `delete --allow-dependents` of
// another one, v3, before the next cycle, were taken for that balance
// emptying v3's root: the cycle chained on, the entry recorded v3 as
// emptied, and the dataset didn't restore. A balance never removes a
// manifest, and v3's was stored when the cycle before listed it.
func TestRunOneSync_ABalanceThenADeleteOfAVersionWithItsManifestIsADelete(t *testing.T) {
	e := newUploadEmulator(t)
	p, src, v1, v2, want := prunedThreeVersions1976(t, e, nil)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	v3 := vs[1].UploadID
	addFile(t, p, src, "d.dat", want)
	nextListedSecond(t) // the balance's chunks list after v2's backup and the entry
	out, err := e.balance(t, p.prefix, v2, nil, "--execute", "--yes", "--threshold", "1")
	require.NoError(t, err, out)
	require.NotEmpty(t, balanceChunks(t, e, p.prefix, v2), "the balance stored chunks of its own:\n%s", out)
	deleteAllowingDependents(t, e, p, v3)
	assert.NotContains(t, prunedOf(t, p), v3)
	assert.Contains(t, prunedOf(t, p), v1)
	n := len(deletionTestVersions(t, e, p.prefix))

	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	assertTakenForADelete(t, e, p, res, v3, n+1, want)
}

// TestRunOneSync_APendingBackupsWindowHidesNoDelete pins #1984 for the two
// ways a compaction's backup is left without the record of its check (#1976
// review rounds 3 and 4): S3 then lists it at the time it was stored, before
// the compaction's manifest, and a chunk an interrupted balance stored
// between them passes for a finished balance's. The cycle after a delete of
// a version whose manifest was stored when the cycle before listed it took
// the delete for that balance's emptying.
func TestRunOneSync_APendingBackupsWindowHidesNoDelete(t *testing.T) {
	// A prune whose check of its compaction failed, or that was stopped
	// before it recorded it, deleted nothing: v1 keeps its manifest.
	t.Run("a prune that deleted nothing", func(t *testing.T) {
		e := newUploadEmulator(t)
		p, _, v1, v2, want := threeVersionsWriter1976(t, e)
		pendingWindow(t, e, p, v2, true)
		quietCycle(t, p)
		assert.Empty(t, prunedOf(t, p), "v1's manifest is stored")
		deleteAllowingDependents(t, e, p, v1)

		res, err := runOneSync(context.Background(), p)
		require.NoError(t, err)
		assertTakenForADelete(t, e, p, res, v1, 3, want)
	})
	// A prune whose check passed but whose record of it failed removed v1's
	// manifest, and the next cycle records v1 pruned; v3 keeps its manifest.
	t.Run("a prune whose record of its check failed", func(t *testing.T) {
		e := newUploadEmulator(t)
		p, src, v1, v2, want := threeVersionsWriter1976(t, e)
		vs := deletionTestVersions(t, e, p.prefix)
		require.Len(t, vs, 3)
		v3 := vs[2].UploadID
		addFile(t, p, src, "d.dat", want)
		pruneWriter(t, e, p, 3)
		require.Len(t, deletionTestVersions(t, e, p.prefix), 3)
		require.NotEmpty(t, e.keysUnder(t, p.prefix, v1), "the prune kept a.dat's chunk")
		pendingWindow(t, e, p, v2, false)
		quietCycle(t, p)
		assert.Equal(t, []string{v1}, prunedOf(t, p), "the cycle after the prune records v1 pruned")
		deleteAllowingDependents(t, e, p, v3)
		n := len(deletionTestVersions(t, e, p.prefix))

		res, err := runOneSync(context.Background(), p)
		require.NoError(t, err)
		assertTakenForADelete(t, e, p, res, v3, n+1, want)
	})
}

// TestRunOneSync_AnEntryWithoutItsPrunedRecordTakesAnEmptiedRootForADelete
// pins #1984's rule for an entry a build before it saved, which records no
// version pruned: a root a balance emptied is taken for a delete, and the
// cycle uploads a full version, the safe way to be wrong.
func TestRunOneSync_AnEntryWithoutItsPrunedRecordTakesAnEmptiedRootForADelete(t *testing.T) {
	e := newUploadEmulator(t)
	p, _, v1, want := emptiedRootWriter(t, e, false)
	paths, err := filepath.Glob(filepath.Join(p.manifestCache.Dir(), "*.json"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	data, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	var f map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &f))
	_, had := f["pruned"]
	assert.True(t, had, "the cycle after the prune recorded v1 pruned")
	delete(f, "pruned")
	data, err = json.Marshal(f)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(paths[0], data, 0o600))

	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	assertTakenForADelete(t, e, p, res, v1, 2, want)
}

// TestRunOneSync_APruneAndABalanceWithNoCycleBetweenAreTakenForADelete pins
// what #1984 still takes for a delete: a `dataset prune` that removed v1's
// manifest, and a balance that then moved what the prune kept of v1, with
// no cycle between them to record v1 pruned. The cycle after uploads a full
// version, a cost, not a loss. TestRunOneSync_ABalanceOfACompactedVersion-
// TheDatasetDoesntReadIsNoDelete is the same with a cycle between.
func TestRunOneSync_APruneAndABalanceWithNoCycleBetweenAreTakenForADelete(t *testing.T) {
	e := newUploadEmulator(t)
	p, v1, _, want := compactedUnreadWriter(t, e, false)
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	assertTakenForADelete(t, e, p, res, v1, 3, want)
}

// TestRunOneSync_APrunedRecordOutlivesASave pins that the entry a cycle with
// a change saves keeps the versions recorded pruned (#1984): a balance that
// empties v1's root after it is no delete.
func TestRunOneSync_APrunedRecordOutlivesASave(t *testing.T) {
	e := newUploadEmulator(t)
	p, src, v1, v2, want := prunedThreeVersions1976(t, e, nil)
	addFile(t, p, src, "d.dat", want)
	assert.Equal(t, []string{v1}, prunedOf(t, p), "the entry saved keeps v1 pruned")
	nextListedSecond(t) // the balance's chunks list after v2's backup
	for i := 0; i < 4 && len(e.keysUnder(t, p.prefix, v1)) > 0; i++ {
		out, err := e.balance(t, p.prefix, v2, nil, "--execute", "--yes", "--threshold", "1")
		require.NoError(t, err, out)
	}
	require.Empty(t, e.keysUnder(t, p.prefix, v1), "a balance of v2 moved v1's last chunk into v2's root")
	n := len(deletionTestVersions(t, e, p.prefix))

	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	t.Logf("parent warning: %s", res.ParentWarning)
	assert.True(t, res.NoChanges)
	assertNotTakenForADelete(t, res.ParentWarning, v1)
	assertEmptiedNoted(t, p, res.ParentWarning, v1, v2)
	assert.Len(t, deletionTestVersions(t, e, p.prefix), n, "no full version")
	assertDatasetRestores(t, e, p.prefix, want)
}

// failRootListing is c with the "/"-delimited listings of upload id's roots,
// as #1984's record lists them, failing with err.
func failRootListing(c *s3.Client, id string, err error) *s3.Client {
	fail := middleware.InitializeMiddlewareFunc("failRootListing", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if l, ok := in.Parameters.(*s3.ListObjectsV2Input); ok && aws.ToString(l.Delimiter) == "/" &&
			strings.HasSuffix(aws.ToString(l.Prefix), "/"+id+"/") {
			return middleware.InitializeOutput{}, middleware.Metadata{}, err
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(fail, middleware.After)
		})
	})
}

// TestRunOneSync_AFailedListingOfAPrunedVersionsRoot pins how #1984's record
// takes a listing of a root that fails. One S3 denies records nothing, and
// the cycle goes on: a root a balance empties before a cycle records it is
// then taken for a delete, the safe way to be wrong. Any other failure is
// the cycle's, as goneUploads' is.
func TestRunOneSync_AFailedListingOfAPrunedVersionsRoot(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		denied bool
	}{
		{"denied", &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}, true},
		{"failed", &smithy.GenericAPIError{Code: "CargoshipTest1984", Message: "cargoship-test 1984 listing failed"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, _, v1, _, _ := threeVersionsWriter1976(t, e)
			pruneWriter(t, e, p, 2)
			require.NotEmpty(t, e.keysUnder(t, p.prefix, v1), "the prune kept a.dat's chunk")
			q := p
			q.s3Client = failRootListing(p.s3Client, v1, tc.err)

			res, err := runOneSync(context.Background(), q)
			if !tc.denied {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "cargoship-test 1984 listing failed")
				return
			}
			require.NoError(t, err)
			assert.True(t, res.NoChanges)
			assert.Empty(t, res.ParentWarning)
			assert.Empty(t, prunedOf(t, p), "nothing recorded")
			quietCycle(t, p)
			assert.Equal(t, []string{v1}, prunedOf(t, p), "the next cycle S3 lets list records v1 pruned")
		})
	}
}

// TestRunOneSync_ASecondPruneAddsToThePrunedRecord pins that a cycle adds
// the versions it finds pruned to those the entry records (#1984): a
// version recorded isn't listed again, so a record of only what a cycle
// found would drop it, and a balance that then empties its root would be
// taken for a delete.
func TestRunOneSync_ASecondPruneAddsToThePrunedRecord(t *testing.T) {
	e := newUploadEmulator(t)
	p, src, v1, v2, want := threeVersionsWriter1976(t, e)
	addFile(t, p, src, "d.dat", want)
	pruneWriter(t, e, p, 3)
	require.NotEmpty(t, e.keysUnder(t, p.prefix, v1), "the prune kept a.dat's chunk")
	quietCycle(t, p)
	require.Equal(t, []string{v1}, prunedOf(t, p))

	pruneWriter(t, e, p, 2)
	require.Len(t, deletionTestVersions(t, e, p.prefix), 2)
	require.NotEmpty(t, e.keysUnder(t, p.prefix, v2), "the prune kept b.dat's chunk")
	quietCycle(t, p)
	assert.ElementsMatch(t, []string{v1, v2}, prunedOf(t, p), "the second cycle adds v2 to v1")
	assertDatasetRestores(t, e, p.prefix, want)
}

// rootListings counts, by upload ID, the "/"-delimited listings of an
// upload's root that a client made, as #1984's record lists them.
type rootListings struct {
	mu sync.Mutex
	n  map[string]int
}

// of returns how many listings of upload id's roots r counted.
func (r *rootListings) of(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n[id]
}

// countRootListings is c with each "/"-delimited listing of a prefix
// ending in "/<id>/" counted in r under id.
func countRootListings(c *s3.Client, r *rootListings) *s3.Client {
	count := middleware.InitializeMiddlewareFunc("countRootListings", func(ctx context.Context,
		in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata,
		error) {
		if l, ok := in.Parameters.(*s3.ListObjectsV2Input); ok && aws.ToString(l.Delimiter) == "/" {
			if root, ok := strings.CutSuffix(aws.ToString(l.Prefix), "/"); ok {
				r.mu.Lock()
				r.n[root[strings.LastIndex(root, "/")+1:]]++
				r.mu.Unlock()
			}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(c.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(count, middleware.After)
		})
	})
}

// TestRunOneSync_ARecordedOrOwnVersionIsntListed pins the cost of #1984's
// record (#2030 review N1). A cycle lists the root of each version the
// cached dataset reads files from: once for one whose manifest is at its
// current root, and twice, with its pre-#1012 root, for one with none
// there. It doesn't list one the entry records pruned, nor the entry's own,
// in any cycle.
func TestRunOneSync_ARecordedOrOwnVersionIsntListed(t *testing.T) {
	e := newUploadEmulator(t)
	p, _, v1, v2, _ := threeVersionsWriter1976(t, e)
	cached, _, err := p.manifestCache.LoadRecorded(cacheKeyFor(p), 0)
	require.NoError(t, err)
	own := cached.UploadID
	require.NotContains(t, []string{v1, v2}, own)
	pruneWriter(t, e, p, 2)
	require.Len(t, deletionTestVersions(t, e, p.prefix), 2)
	require.NotEmpty(t, e.keysUnder(t, p.prefix, v1), "the prune kept a.dat's chunk")

	for _, tc := range []struct {
		name string
		v1   int
	}{
		{"the cycle that records v1 pruned", 2},
		{"a cycle after it", 0},
	} {
		r := &rootListings{n: map[string]int{}}
		q := p
		q.s3Client = countRootListings(p.s3Client, r)
		quietCycle(t, q)
		assert.Equal(t, []string{v1}, prunedOf(t, p), tc.name)
		assert.Equal(t, tc.v1, r.of(v1), "%s: v1, which has no manifest", tc.name)
		assert.Equal(t, 1, r.of(v2), "%s: v2, whose manifest is at its current root", tc.name)
		assert.Zero(t, r.of(own), "%s: the entry's own version", tc.name)
	}
}
