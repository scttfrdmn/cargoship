//go:build integration

package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// `balance --execute` records what it does in the budget store (#1473): its
// new chunks are an accrual entry of their own, a cohort named by their chunk
// IDs, and the chunks it vacated close against the cohort each is in. Every
// deletion and reconcile after it divides the upload by (class, cohort), so
// after any number of balances a reconcile finds the ledger as S3 stores it.

// recordedUpload uploads n files of size random bytes over 4 shards in
// STANDARD_IA for project p, always chunked, and returns its prefix and ID.
// Two files make one chunk a balance vacates; six make one it keeps.
func recordedUpload(t *testing.T, e *uploadEmulator, name string, n, size int) (prefix, id string) {
	t.Helper()
	src := t.TempDir()
	for i := range n {
		buf := make([]byte, size)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%03d.dat", i)), buf, 0o600))
	}
	_, err := e.upload(t, src, name, "--direct-upload=false", "--shard-count", "4", "--storage-class", "STANDARD_IA", "--project", "p")
	require.NoError(t, err)
	id = uploadIDFromKeys(t, name, e.keys(t, name))
	require.Len(t, openEntriesOf(t, id), 1, "the upload recorded its entry")
	measure(t)
	return name, id
}

// measure has reconcile measure the entries recorded on their raw size, as
// an upload's is, so a later reconcile that finds nothing to change finds the
// ledger as stored.
func measure(t *testing.T) {
	t.Helper()
	out, err := reconcileCLI(t, "p", "--apply")
	require.NoError(t, err, out)
	assertReconciledClean(t, "measured")
}

// balanceOnce runs `balance --execute --yes --threshold 1.01` on the upload,
// made imbalanced again first (reimbalance), so it rebalances it again and
// again (#2629), and returns what it printed and the keys of the chunks it
// wrote.
func (e *uploadEmulator) balanceOnce(t *testing.T, prefix, id string) (string, []string) {
	t.Helper()
	return e.balanceOnceTo(t, prefix, id, nil)
}

// balanceOnceTo is balanceOnce with the files of layout recorded in its
// shards first, as reimbalance does.
func (e *uploadEmulator) balanceOnceTo(t *testing.T, prefix, id string, layout map[string]int) (string, []string) {
	t.Helper()
	e.reimbalance(t, prefix, id, layout)
	before := rebalanceChunks(e.keys(t, prefix))
	out, err := e.balance(t, prefix, id, nil, "--execute", "--yes", "--threshold", "1.01")
	require.NoError(t, err, out)
	var written []string
	for _, k := range rebalanceChunks(e.keys(t, prefix)) {
		if !slices.Contains(before, k) {
			written = append(written, k)
		}
	}
	require.NotEmpty(t, written, "the balance wrote chunks:\n%s", out)
	return out, written
}

// chunkIDOf is the M of a key named shard-N/chunk-rebalance-M.tar.zst.
func chunkIDOf(t *testing.T, key string) int64 {
	t.Helper()
	m := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(path.Base(key), "chunk-rebalance-"), ".zst"), ".tar")
	id, err := strconv.ParseInt(m, 10, 64)
	require.NoError(t, err, key)
	return id
}

// rangeOfKeys is the range of the chunk IDs of keys.
func rangeOfKeys(t *testing.T, keys []string) cost.ChunkRange {
	t.Helper()
	var r cost.ChunkRange
	for i, k := range keys {
		id := chunkIDOf(t, k)
		if i == 0 || id < r.From {
			r.From = id
		}
		if i == 0 || id > r.To {
			r.To = id
		}
	}
	return r
}

// cohortOf is the entry of upload id whose chunk range is r.
func cohortOf(t *testing.T, id string, r cost.ChunkRange) cost.AccrualEntry {
	t.Helper()
	for _, en := range accrualEntryOf(t, id) {
		if en.Chunks != nil && *en.Chunks == r {
			return en
		}
	}
	t.Fatalf("upload %s has no entry of its chunks %s", id, r)
	return cost.AccrualEntry{}
}

// sizeOf is the size of the object at key.
func (e *uploadEmulator) sizeOf(t *testing.T, key string) int64 {
	t.Helper()
	out, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err)
	return aws.ToInt64(out.ContentLength)
}

// rawOf is what upload id's entries count towards the volume quota.
func rawOf(t *testing.T, id string) int64 {
	t.Helper()
	var n int64
	for _, en := range accrualEntryOf(t, id) {
		n += en.RawBytes
	}
	return n
}

// assertReconciledClean is assertReconciled, and that it leaves no entry as
// shared_class.
func assertReconciledClean(t *testing.T, msg string) {
	t.Helper()
	out, err := reconcileCLI(t, "p")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Nothing to change in the accrual ledger.", "%s: the ledger holds what is stored:\n%s", msg, out)
	assert.NotContains(t, out, string(cost.ReconcileSharedClass), msg)
}

// TestCountRequests_ByTheClassOfTheObject (#1960 review, N2): a client the
// counter wraps counts a manifest's PUT and GET at STANDARD's tiers, and a
// chunk's at the data's, from each request's own input.
func TestCountRequests_ByTheClassOfTheObject(t *testing.T) {
	e := newUploadEmulator(t)
	var c requestCounter
	client := countRequests(e.s3, &c)
	ctx := context.Background()
	for _, k := range []string{"p/uploads/u1/manifest.json.gz", "p/uploads/u1/shard-0/chunk-rebalance-5.tar.zst"} {
		_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k), Body: strings.NewReader("x")})
		require.NoError(t, err)
		got, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		require.NoError(t, got.Body.Close())
	}
	_, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket)})
	require.NoError(t, err)
	assert.Equal(t, cost.AccrualRequests{Puts: 1, Gets: 1, StandardPuts: 1, StandardGets: 1, Lists: 1}, c.requests())
}

// TestBalance_RecordsEachRunsCohort: each balance opens an entry for the
// chunks it wrote, at the balance, with a fresh minimum and its requests and
// none of the volume quota, and closes the chunks it vacated against the
// entry they are in: the upload's own for the first, the previous balance's
// after it, each booking its own early deletion.
//
// #2629: the first balance spreads the upload's two files, in one chunk,
// over two shards, and vacates that chunk. Each later one finds both in one
// shard again (reimbalance), each alone in its chunk, and moves one: moving
// the other too would only swap two shards. So the second balance vacates one
// of the first's two chunks, a partial close of its entry, and the third the
// second's one chunk, which closes that entry whole.
func TestBalance_RecordsEachRunsCohort(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	prefix, id := recordedUpload(t, e, "bal", 2, 16<<10)
	prev := accrualEntryOf(t, id)[0]
	raw := rawOf(t, id)
	require.Positive(t, raw)

	for run := 1; run <= 3; run++ {
		started := time.Now().Add(-time.Second)
		out, written := e.balanceOnce(t, prefix, id)
		want := 1
		if run == 1 {
			want = 2 // two files over two shards
		}
		require.Len(t, written, want, "run %d", run)
		assert.Contains(t, out, fmt.Sprintf("Budget store: opened an accrual entry for the %d new %s", want,
			plural(want, "chunk", "chunks")), "run %d", run)
		assert.Contains(t, out, "whose 30-day minimum storage duration starts now", "run %d", run)
		assert.Contains(t, out, "Budget store: closed 1 accrual entry of the chunks it vacated, booking $", "run %d", run)

		c := cohortOf(t, id, rangeOfKeys(t, written))
		assert.Equal(t, cost.AccrualRebalanced, c.Origin)
		assert.Equal(t, "p", c.Project)
		assert.Equal(t, cargoconfig.StorageClassStandardIA, c.Class)
		var stored int64
		for _, k := range written {
			stored += e.sizeOf(t, k)
		}
		assert.Equal(t, stored, c.StoredBytes)
		assert.Equal(t, int64(want), c.Objects)
		assert.Zero(t, c.RawBytes)
		assert.Equal(t, 30, c.MinDays)
		assert.WithinRange(t, c.Start, started, time.Now(), "a fresh minimum, from this balance")
		assert.Positive(t, c.OneTime.ListCost, "the balance's requests")
		assert.Equal(t, raw, rawOf(t, id), "run %d: the volume quota is as the upload left it", run)

		// The chunks it vacated were the previous entry's: all of it, but
		// for the second balance, which vacates one of the first's two.
		was := cohortOrOwn(t, id, prev)
		require.NotEmpty(t, was.Closes, "run %d closes the entry it vacated", run)
		last := was.Closes[len(was.Closes)-1]
		assert.Equal(t, cost.CloseRebalance, last.Reason)
		assert.WithinRange(t, last.At, started, time.Now())
		end, closed := was.ClosedAt()
		if run == 2 {
			assert.False(t, closed, "run 2 closes part of the entry it vacated")
			assert.False(t, last.Whole)
			assert.Equal(t, int64(1), last.Objects, "the chunk it vacated")
			assert.Equal(t, int64(1), last.RemainingObjects, "the chunk it left")
		} else {
			require.True(t, closed, "run %d closes the entry it vacated", run)
			assert.WithinRange(t, end, started, time.Now())
		}
		assert.Positive(t, was.Cost(was.Start, time.Now().Add(time.Second)).EarlyDeletion.ListCost,
			"run %d: inside its own 30 days", run)

		assertReconciledClean(t, fmt.Sprintf("after %d balances", run))
		prev = c
	}
}

// cohortOrOwn is the entry of upload id that is en, as the ledger holds it
// now.
func cohortOrOwn(t *testing.T, id string, en cost.AccrualEntry) cost.AccrualEntry {
	t.Helper()
	for _, got := range accrualEntryOf(t, id) {
		if got.ID == en.ID {
			return got
		}
	}
	t.Fatalf("upload %s has no entry %s", id, en.ID)
	return cost.AccrualEntry{}
}

// TestBalance_ADeletionAfterBalancesResolvesEachCohort: after one, two and
// three balances that keep chunks, so the upload's own entry and more than
// one cohort are open in one class, a delete that S3 confirmed only in part
// closes each entry by what was deleted of it, leaving none ambiguous.
func TestBalance_ADeletionAfterBalancesResolvesEachCohort(t *testing.T) {
	for n := 1; n <= 3; n++ {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			e := newUploadEmulator(t)
			deletionStore(t)
			prefix, id := recordedUpload(t, e, "keep", 6, 16<<10)
			for range n {
				e.balanceOnce(t, prefix, id)
			}
			assertReconciledClean(t, "balanced")
			open := openEntryCount(t, id)
			require.Greater(t, open, 1, "the upload's own entry and a cohort are open in one class")

			// Delete one stored object of each open entry, as a delete S3
			// refused the rest of would.
			var gone []string
			keys := e.keys(t, prefix)
			for _, en := range accrualEntryOf(t, id) {
				if _, closed := en.ClosedAt(); closed {
					continue
				}
				i := slices.IndexFunc(keys, func(k string) bool { return ownedBy(t, en, k) })
				require.GreaterOrEqual(t, i, 0, "entry %s has an object stored", en.ID)
				gone = append(gone, keys[i])
			}
			ctx := context.Background()
			rec := listBeforeDeletion(ctx, &bytes.Buffer{}, e.s3, e.bucket, cost.CloseDelete, []uploadAt{{prefix: prefix, id: id}}, gone, nil)
			require.NotNil(t, rec)
			deleteKeys(t, e, gone...)
			var out, errOut bytes.Buffer
			rec.record(ctx, &out, &errOut, gone)
			assert.Empty(t, errOut.String(), "no entry is left open as ambiguous")
			assert.Contains(t, out.String(), fmt.Sprintf("Budget store: closed %d accrual entries of what was deleted", open))
			assertReconciledClean(t, "after the deletion")
		})
	}
}

// openEntryCount is how many of upload id's entries are open.
func openEntryCount(t *testing.T, id string) int {
	t.Helper()
	n := 0
	for _, en := range accrualEntryOf(t, id) {
		if _, closed := en.ClosedAt(); !closed {
			n++
		}
	}
	return n
}

// ownedBy reports whether key is a data object of en's cohort: a balance
// chunk in its range, or for the upload's own entry, a chunk that isn't one.
func ownedBy(t *testing.T, en cost.AccrualEntry, key string) bool {
	t.Helper()
	if !strings.Contains(key, "/shard-") {
		return false
	}
	if !strings.Contains(path.Base(key), "chunk-rebalance-") {
		return en.Chunks == nil
	}
	id := chunkIDOf(t, key)
	return en.Chunks != nil && id >= en.Chunks.From && id <= en.Chunks.To
}

// TestBalance_APruneAfterBalancesClosesTheCohort: a version a balance
// rewrote one, two or three times, whose newer version keeps one of its
// files: `dataset prune` deletes the chunk of the files the newer version
// changed, and closes it against the last balance's cohort.
func TestBalance_APruneAfterBalancesClosesTheCohort(t *testing.T) {
	for n := 1; n <= 3; n++ {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			e := newUploadEmulator(t)
			deletionStore(t)
			// #2629: a balance moves only what lowers the imbalance, and
			// moves a file that is the last of its shard, larger than the
			// rest, only to finish emptying a chunk it took from. So c.dat
			// is smaller than a.dat and b.dat, and each balance but the
			// last has c.dat recorded in another shard: it moves a.dat
			// alone, leaving b.dat and c.dat in the chunk the sync wrote.
			// The last has all three in one shard, and moves c.dat and
			// a.dat to one new chunk and b.dat, emptying that chunk, to
			// another.
			want := map[string]string{"a.dat": randomText(t, 5<<20+1<<19), "b.dat": randomText(t, 5<<20+1<<19),
				"c.dat": randomText(t, 3<<20+1<<19)}
			src := writeSourceTree(t, want)
			args := []string{"--project", "p", "--shard-count", "4", "--storage-class", "STANDARD_IA"}
			require.NoError(t, e.sync(t, src, "ds", args...))
			measure(t)
			ms := e.manifestsUnder(t, "ds")
			require.Len(t, ms, 1)
			v1 := ms[0].UploadID
			var written []string
			for run := 1; run <= n; run++ {
				layout := map[string]int{"a.dat": 0, "b.dat": 0, "c.dat": 1}
				if run == n {
					layout["c.dat"] = 0
				}
				_, written = e.balanceOnceTo(t, "ds", v1, layout)
			}
			last := cohortOf(t, v1, rangeOfKeys(t, written))
			assertReconciledClean(t, "balanced")
			touchFile(t, src, "a.dat", randomText(t, 5<<20+1<<19), time.Now().Add(time.Minute))
			touchFile(t, src, "c.dat", randomText(t, 3<<20+1<<19), time.Now().Add(time.Minute))
			require.NoError(t, e.sync(t, src, "ds", args...))
			measure(t)

			out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/ds", "--dataset-id", ms[0].DatasetID,
				"--keep-last", "1", "--force", "--region", testRegion)
			require.NoError(t, err, out)
			assert.NotContains(t, out, "left open", out)
			got := cohortOrOwn(t, v1, last)
			require.NotEmpty(t, got.Closes, "the prune closes the cohort:\n%s", out)
			c := got.Closes[len(got.Closes)-1]
			assert.Equal(t, cost.ClosePrune, c.Reason)
			assert.False(t, c.Whole, "b.dat's chunk is kept")
			assert.Equal(t, int64(1), c.Objects)
			assert.Equal(t, int64(1), c.RemainingObjects)
			assertReconciledClean(t, "after the prune")
		})
	}
}

// TestBalance_LeavesTheAncestorsChunksAndTheirEntry: a version whose manifest
// a prune compacted names its pruned parent's chunk, under the parent's root.
// #2659: a balance moves only the version's own files, so it leaves that
// chunk where it is, and the parent's entry open, however often it runs. A
// balance moved the parent's file too, writing its bytes again under the
// version's root, and once it vacated the chunk, deleted it and closed it
// against the parent's entry (#1941 review, F2), booking an early deletion.
// That a balance by an earlier release left is still in buckets; delete and
// prune close what they delete of it.
func TestBalance_LeavesTheAncestorsChunksAndTheirEntry(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	src := writeSourceTree(t, map[string]string{"a.dat": randomText(t, 5<<20+1<<19), "b.dat": randomText(t, 5<<20+1<<19)})
	args := []string{"--project", "p", "--shard-count", "4", "--storage-class", "STANDARD_IA"}
	require.NoError(t, e.sync(t, src, "ds", args...))
	measure(t)
	touchFile(t, src, "a.dat", randomText(t, 5<<20+1<<19), time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, "ds", args...))
	measure(t)
	ms := e.manifestsUnder(t, "ds")
	require.Len(t, ms, 2)
	if ms[0].VersionOrdinal > ms[1].VersionOrdinal {
		ms[0], ms[1] = ms[1], ms[0]
	}
	v1, v2 := ms[0].UploadID, ms[1].UploadID
	e.pruneKeepLast(t, "ds", ms[0].DatasetID, "1")
	require.Len(t, openEntriesOf(t, v1), 1, "v1's b.dat, which v2 names, is left")
	require.NotEmpty(t, e.keysUnder(t, "ds", v1), "v1's b.dat chunk is stored")
	assertReconciledClean(t, "pruned")
	entry, keys := openEntriesOf(t, v1), e.keysUnder(t, "ds", v1)

	url := "s3://" + e.bucket + "/ds/uploads/" + v2
	for range 3 {
		out, err := runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--threshold", "1.01", "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "1 file of other upload ("+v1+") left where they are")
	}
	assert.Equal(t, keys, e.keysUnder(t, "ds", v1), "v1's b.dat chunk is where it was")
	assert.Equal(t, entry, openEntriesOf(t, v1), "v1's entry is as the prune left it")
	for _, c := range closesOf(t, v1)[cargoconfig.StorageClassStandardIA] {
		assert.NotEqual(t, cost.CloseRebalance, c.Reason, "no balance closed v1's entry")
	}
	assertReconciledClean(t, "after the balances")
}

// TestBalance_AnOrphanIsCountedInTheUploadsOwnEntry: a balance whose
// manifest write went unanswered keeps its new chunks and records nothing, so
// nothing names them; a reconcile counts them in the upload's own entry and
// reports them as unattributed.
func TestBalance_AnOrphanIsCountedInTheUploadsOwnEntry(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	prefix, id := recordedUpload(t, e, "orphan", 6, 16<<10)
	before := accrualEntryOf(t, id)
	f := &balanceFaults{manifestKey: "manifest.json.gz", manifestReplies: []int{0}}
	out, err := e.rebalanceThrough(t, f, prefix, id)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "are kept")
	orphans := rebalanceChunks(e.keys(t, prefix))
	require.NotEmpty(t, orphans, "the new chunks are kept")
	assert.Equal(t, before, accrualEntryOf(t, id), "a balance whose manifest isn't stored records nothing")

	var size int64
	for _, k := range orphans {
		size += e.sizeOf(t, k)
	}
	own := accrualEntryOf(t, id)[0]
	ownBytes, _ := openSizeOf(own)
	out, err = reconcileCLI(t, "p", "--apply")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Unattributed balance chunks (counted in their upload's entry of its own data):")
	assert.Contains(t, out, fmt.Sprintf("in %d objects", len(orphans)))
	got := cohortOrOwn(t, id, own)
	bytes, _ := openSizeOf(got)
	assert.Equal(t, ownBytes+size, bytes, "the orphans are counted in the upload's own entry")
	assertReconciledClean(t, "once counted")
}

// openSizeOf is what en stores open: its last partial close's remaining, or
// its stored size.
func openSizeOf(en cost.AccrualEntry) (int64, int64) {
	for i := len(en.Closes) - 1; i >= 0; i-- {
		if c := en.Closes[i]; !c.Whole {
			return c.RemainingBytes, c.RemainingObjects
		}
	}
	return en.StoredBytes, en.Objects
}

// TestBalance_RecordingAgainOpensItsCohortOnce: recording a balance again
// (a replay of its record) finds its cohort, and changes nothing.
func TestBalance_RecordingAgainOpensItsCohortOnce(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	prefix, id := recordedUpload(t, e, "replay", 2, 16<<10)
	_, written := e.balanceOnce(t, prefix, id)
	once := accrualEntryOf(t, id)

	ctx := context.Background()
	rec := listBeforeRebalance(ctx, &bytes.Buffer{}, e.s3, e.bucket, uploadAt{prefix: prefix, id: id},
		&pipeline.RebalanceResult{NewChunkKeys: written}, nil, false)
	require.NotNil(t, rec)
	var out, errOut bytes.Buffer
	rec.record(ctx, &out, &errOut, nil)
	assert.Empty(t, errOut.String())
	assert.NotContains(t, out.String(), "opened an accrual entry")
	assert.Equal(t, once, accrualEntryOf(t, id), "the replay opens nothing")
}

// TestBalance_RecordsNothingWithoutABudgetStore: with no budget store, a
// balance makes none.
func TestBalance_RecordsNothingWithoutABudgetStore(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, "nostore", 2, 16<<10, 4, "STANDARD")
	require.False(t, budgetStoreExists())
	out, _ := e.balanceOnce(t, prefix, id)
	assert.NotContains(t, out, "Budget store")
	assert.False(t, budgetStoreExists(), "a balance doesn't create a budget store")
}
