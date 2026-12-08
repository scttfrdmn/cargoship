package cost

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// A balance's accrual (#1473): its new chunks are a cohort of their own, and
// every deletion and reconcile after it divides the upload's data by (class,
// cohort). These tests keep an upload's stored objects (objects), make each
// balance's deletion and listing from them as the cmd side does
// (deletion_accrual.go), and check the ledger after each.

// ia is the tests' class: 30 days' minimum.
const ia = config.StorageClassStandardIA

// stored is an object of the upload: its balance chunk ID (-1 for an object
// that isn't one), class and size.
type stored struct {
	chunk int64
	class string
	bytes int64
}

// objects is what the upload stores, by key under its root.
type objects map[string]stored

// own is an object of the upload's own chunks.
func own(bytes int64) stored { return stored{chunk: -1, class: string(ia), bytes: bytes} }

// chunkAt is a balance chunk with id.
func chunkAt(id, bytes int64) stored { return stored{chunk: id, class: string(ia), bytes: bytes} }

// listed is w as a reconcile's listing finds it.
func (w objects) listed() ListedUpload {
	u := ListedUpload{Data: map[string]ListedClass{}, Manifest: true, Newest: recordedAt}
	for _, k := range slices.Sorted(maps.Keys(w)) {
		o := w[k]
		m := u.Data[o.class]
		m.Bytes, m.Objects = m.Bytes+o.bytes, m.Objects+1
		u.Data[o.class] = m
		if o.chunk >= 0 {
			u.Rebalance = append(u.Rebalance, ListedChunk{ID: o.chunk, Class: o.class, Bytes: o.bytes})
		}
	}
	return u
}

// deletionFrom is what a deletion that took w from before to after did, as
// accrualDeletionOf gives it, every object gone confirmed deleted.
func deletionFrom(upload string, reason CloseReason, before, after objects) (AccrualDeletion, bool) {
	d := AccrualDeletion{UploadID: upload, Location: testLocation, Reason: reason}
	classes := map[string]DeletedClass{}
	for k, o := range before {
		if _, left := after[k]; left {
			continue
		}
		c := classes[o.class]
		c.DeletedBytes, c.DeletedObjects = c.DeletedBytes+o.bytes, c.DeletedObjects+1
		classes[o.class] = c
		if o.chunk >= 0 {
			d.Chunks = append(d.Chunks, DeletedChunk{ListedChunk: ListedChunk{ID: o.chunk, Class: o.class, Bytes: o.bytes}, Deleted: true})
		}
	}
	switch {
	case len(classes) == 0:
		return d, false
	case len(after) == 0:
		d.Whole, d.Chunks = true, nil
		return d, true
	}
	for k, o := range after {
		c, ok := classes[o.class]
		if !ok {
			continue
		}
		c.RemainingBytes, c.RemainingObjects = c.RemainingBytes+o.bytes, c.RemainingObjects+1
		classes[o.class] = c
		if o.chunk >= 0 {
			d.Chunks = append(d.Chunks, DeletedChunk{ListedChunk: ListedChunk{ID: o.chunk, Class: o.class, Bytes: o.bytes}})
		}
		_ = k
	}
	slices.SortFunc(d.Chunks, func(a, b DeletedChunk) int { return int(a.ID - b.ID) })
	d.Classes = classes
	return d, true
}

// testRequests is a balance's requests in the tests.
var testRequests = AccrualRequests{Puts: 2, Lists: 3, Gets: 4, StandardPuts: 5, StandardGets: 6, RetrievedBytes: 2000}

// balanceRun is one `balance --execute`: at at, it writes chunks from ID from
// of sizes, and deletes the keys vacate.
type balanceRun struct {
	at     time.Time
	from   int64
	sizes  []int64
	vacate []string
}

// rebalanceOf is what run does to w, as RecordRebalance is given it, and w
// after it.
func rebalanceOf(t *testing.T, w objects, run balanceRun) (AccrualRebalance, objects) {
	t.Helper()
	before := maps.Clone(w)
	var bytes int64
	for i, size := range run.sizes {
		before[fmt.Sprintf("shard-%d/chunk-rebalance-%d.tar.zst", i, run.from+int64(i))] = chunkAt(run.from+int64(i), size)
		bytes += size
	}
	after := maps.Clone(before)
	for _, k := range run.vacate {
		require.Contains(t, after, k, "a balance vacates a chunk the upload stores")
		delete(after, k)
	}
	r := AccrualRebalance{
		UploadID: "up-a", Location: testLocation,
		Chunks: ChunkRange{From: run.from, To: run.from + int64(len(run.sizes)) - 1},
		Class:  string(ia), Bytes: bytes, Objects: int64(len(run.sizes)), Region: "us-east-1", Requests: testRequests,
	}
	if d, ok := deletionFrom("up-a", CloseRebalance, before, after); ok {
		r.Vacated = &d
	}
	return r, after
}

// rebalance plans r at at against l, priced from the fallback table.
func rebalance(t *testing.T, l AccrualLedger, r AccrualRebalance, at time.Time) (AccrualLedger, RebalanceReport) {
	t.Helper()
	out, rep, err := planRebalance(l, r, at, func(e *AccrualEntry) {
		accrualPricer{contract: pricelist.NewContract(nil)}.rebalanced(e, premiums{}, at, r.Requests)
	})
	require.NoError(t, err)
	require.NoError(t, out.Validate())
	return out, rep
}

// balanced runs runs on the upload, from w and l, and returns the ledger and
// what is stored after them.
func balanced(t *testing.T, l AccrualLedger, w objects, runs ...balanceRun) (AccrualLedger, objects) {
	t.Helper()
	for _, run := range runs {
		var r AccrualRebalance
		r, w = rebalanceOf(t, w, run)
		l, _ = rebalance(t, l, r, run.at)
	}
	return l, w
}

// primaryOf is the upload's own data's entry: 2000 bytes in two chunks of
// STANDARD_IA, recorded at recordedAt, and the objects it stands for.
func primaryOf() (AccrualEntry, objects) {
	e := locatedEntry("a", "p", ia, 1800, 2000, 2)
	return e, objects{"shard-0/chunk-0.tar.zst": own(1000), "shard-0/chunk-1.tar.zst": own(1000)}
}

// cohortOfRange is l's entry of the upload whose range is r.
func cohortOfRange(t *testing.T, l AccrualLedger, r ChunkRange) AccrualEntry {
	t.Helper()
	for _, e := range l.Entries {
		if e.Chunks != nil && *e.Chunks == r {
			return e
		}
	}
	t.Fatalf("no entry of chunks %s in %d entries", r, len(l.Entries))
	return AccrualEntry{}
}

// rawBytesOf is what l's entries count towards the volume quota.
func rawBytesOf(l AccrualLedger) int64 {
	var n int64
	for _, e := range l.Entries {
		n += e.RawBytes
	}
	return n
}

// reconcileClean checks that a reconcile of w at at finds l as w stores it:
// each open entry unchanged, none skipped.
func reconcileClean(t *testing.T, l AccrualLedger, w objects, at time.Time, msg string) {
	t.Helper()
	out, rep, err := planReconcile(l, ReconcileRequest{At: at, Listings: []ReconcileListing{
		listingAt(testLocation, map[string]ListedUpload{"up-a": w.listed()})}}, testOpen, nil)
	require.NoError(t, err, msg)
	assert.Empty(t, rep.Changes, "%s: reconcile changes nothing", msg)
	assert.Empty(t, skipCodes(rep), "%s: and skips nothing (no shared_class)", msg)
	open := 0
	for _, e := range out.Entries {
		if _, _, ok := e.openSize(); ok {
			open++
		}
	}
	assert.Equal(t, open, rep.Unchanged, "%s: every open entry is as listed", msg)
}

// TestPlanRebalance_OpensACohortAndClosesWhatItVacated: a balance's new
// chunks open an entry of their own, at the balance, with a fresh minimum
// and the balance's requests, and none of the volume quota; the chunk it
// vacated closes against the upload's own entry, booking its early deletion
// there. A reconcile then finds the ledger as S3 stores it.
func TestPlanRebalance_OpensACohortAndClosesWhatItVacated(t *testing.T) {
	primary, w := primaryOf()
	at := recordedAt.AddDate(0, 0, 10)
	r, after := rebalanceOf(t, w, balanceRun{at: at, from: 500, sizes: []int64{600, 400}, vacate: []string{"shard-0/chunk-1.tar.zst"}})
	l, rep := rebalance(t, AccrualLedger{Entries: []AccrualEntry{primary}}, r, at)

	require.NotNil(t, rep.Opened, "the new chunks open an entry: %+v", rep)
	e := cohortOfRange(t, l, ChunkRange{From: 500, To: 501})
	assert.Equal(t, rep.Opened.EntryID, e.ID)
	assert.Equal(t, AccrualRebalanced, e.Origin)
	assert.Equal(t, "p", e.Project, "the upload's project")
	assert.Equal(t, "up-a", e.UploadID)
	assert.Equal(t, testLocation, e.Location)
	assert.Equal(t, ia, e.Class)
	assert.Equal(t, int64(1000), e.StoredBytes)
	assert.Equal(t, int64(2), e.Objects)
	assert.Zero(t, e.RawBytes, "the upload's record counted its data")
	assert.Equal(t, rawBytesOf(AccrualLedger{Entries: []AccrualEntry{primary}}), rawBytesOf(l), "the volume quota is as the upload left it")
	assert.Equal(t, at, e.Start, "a fresh minimum, from the balance")
	assert.Equal(t, 30, e.MinDays)
	assert.Equal(t, tableRate(ia, 1).List, e.Rate.List, "the current price")
	std := config.StorageClassStandard
	want := pricingfallback.PutRequestPrice(ia)*2/1000 + pricingfallback.PutRequestPrice(std)*3/1000 +
		pricingfallback.GetRequestPrice(ia)*4/1000 + pricingfallback.RetrievalPricePerGB(ia, "")*2000/float64(gib) +
		pricingfallback.PutRequestPrice(std)*5/1000 + pricingfallback.GetRequestPrice(std)*6/1000
	require.NotEqual(t, pricingfallback.PutRequestPrice(ia), pricingfallback.PutRequestPrice(std), "the test tells the tiers apart")
	require.NotEqual(t, pricingfallback.GetRequestPrice(ia), pricingfallback.GetRequestPrice(std), "the test tells the tiers apart")
	assert.InDelta(t, want, e.OneTime.ListCost, 1e-15, "the balance's requests, booked on its entry, its manifests' at STANDARD's tiers")
	assert.Positive(t, e.OneTime.ListCost)

	require.NotNil(t, rep.Vacated)
	assert.Equal(t, []DeletionCode{DeletionPartial}, closedCodes(*rep.Vacated))
	assert.Empty(t, leftCodes(*rep.Vacated))
	p := entryByID(t, l, primary.ID)
	require.Len(t, p.Closes, 1)
	c := p.Closes[0]
	assert.Equal(t, CloseRebalance, c.Reason)
	assert.Equal(t, int64(1000), c.StoredBytes, "chunk-1, vacated")
	assert.Equal(t, int64(1000), c.RemainingBytes, "chunk-0: the new chunks are their own entry's, not left of the upload's")
	assert.Equal(t, int64(1), c.RemainingObjects)
	early := earlyDeletion(primary, 1000, 1, at)
	assertAmount(t, early.ListCost, early.NetCost, rep.Vacated.Closed[0].EarlyDeletion, "chunk-1's rest of 30 days")
	require.Positive(t, early.ListCost)

	reconcileClean(t, l, after, at.Add(time.Hour), "after the balance")
}

// TestPlanRebalance_ALaterBalanceClosesAnEarliersCohort: a balance that
// vacates chunks an earlier balance wrote closes them against that balance's
// entry, booking the rest of the minimum that began at that balance; and one
// that vacates chunks of several cohorts closes each against its own.
func TestPlanRebalance_ALaterBalanceClosesAnEarliersCohort(t *testing.T) {
	primary, w := primaryOf()
	t1, t2, t3 := recordedAt.AddDate(0, 0, 10), recordedAt.AddDate(0, 0, 20), recordedAt.AddDate(0, 0, 25)
	l, w := balanced(t, AccrualLedger{Entries: []AccrualEntry{primary}}, w,
		balanceRun{at: t1, from: 500, sizes: []int64{600, 400}, vacate: []string{"shard-0/chunk-1.tar.zst"}})
	first := cohortOfRange(t, l, ChunkRange{From: 500, To: 501})

	// The second vacates both of the first's chunks.
	r, w := rebalanceOf(t, w, balanceRun{at: t2, from: 9000, sizes: []int64{700, 300},
		vacate: []string{"shard-0/chunk-rebalance-500.tar.zst", "shard-1/chunk-rebalance-501.tar.zst"}})
	l, rep := rebalance(t, l, r, t2)
	require.NotNil(t, rep.Vacated)
	assert.Equal(t, []DeletionCode{DeletionClosed}, closedCodes(*rep.Vacated), "the first's entry closes whole")
	assert.Empty(t, leftCodes(*rep.Vacated))
	got := entryByID(t, l, first.ID)
	end, closed := got.ClosedAt()
	require.True(t, closed)
	assert.Equal(t, t2, end)
	assert.Equal(t, CloseRebalance, got.Closes[0].Reason)
	early := earlyDeletion(first, 1000, 2, t2)
	require.Positive(t, early.ListCost, "deleted 10 days into the 30 that began at the first balance")
	assertAmount(t, early.ListCost, early.NetCost, rep.Vacated.Closed[0].EarlyDeletion, "the first's own minimum, at its own rates")
	assert.Len(t, entryByID(t, l, primary.ID).Closes, 1, "the upload's own entry isn't touched again")
	reconcileClean(t, l, w, t2.Add(time.Hour), "after two balances")

	// The third vacates the upload's last chunk and one of the second's.
	second := cohortOfRange(t, l, ChunkRange{From: 9000, To: 9001})
	r, w = rebalanceOf(t, w, balanceRun{at: t3, from: 20000, sizes: []int64{1000},
		vacate: []string{"shard-0/chunk-0.tar.zst", "shard-0/chunk-rebalance-9000.tar.zst"}})
	l, rep = rebalance(t, l, r, t3)
	require.NotNil(t, rep.Vacated)
	assert.ElementsMatch(t, []DeletionCode{DeletionClosed, DeletionPartial}, closedCodes(*rep.Vacated))
	assert.Empty(t, leftCodes(*rep.Vacated))
	byEntry := map[string]DeletionClose{}
	for _, c := range rep.Vacated.Closed {
		byEntry[c.EntryID] = c
	}
	require.Contains(t, byEntry, primary.ID)
	assert.Equal(t, DeletionClosed, byEntry[primary.ID].Code, "chunk-0 was the last of the upload's own")
	require.Contains(t, byEntry, second.ID)
	assert.Equal(t, DeletionPartial, byEntry[second.ID].Code)
	assert.Equal(t, int64(700), byEntry[second.ID].DeletedBytes, "chunk-rebalance-9000")
	assert.Equal(t, int64(300), byEntry[second.ID].RemainingBytes, "chunk-rebalance-9001")
	e2 := earlyDeletion(second, 700, 1, t3)
	assertAmount(t, e2.ListCost, e2.NetCost, byEntry[second.ID].EarlyDeletion, "the second's own minimum")
	assert.Zero(t, rawBytesOf(l)-primary.RawBytes, "three balances leave the volume quota as the upload left it")
	reconcileClean(t, l, w, t3.Add(time.Hour), "after three balances")
}

// keptRuns are three balances that keep every chunk: each one's cohort stays
// open beside the upload's own.
func keptRuns() []balanceRun {
	return []balanceRun{
		{at: recordedAt.AddDate(0, 0, 10), from: 500, sizes: []int64{600, 400}},
		{at: recordedAt.AddDate(0, 0, 12), from: 9000, sizes: []int64{700, 300}},
		{at: recordedAt.AddDate(0, 0, 14), from: 20000, sizes: []int64{250, 750}},
	}
}

// TestPlanDeletion_ResolvesEachCohortAfterBalances: after one, two and three
// balances, a prune, and a delete that failed part-way, each close what they
// deleted against the entry it is in, the upload's own or a balance's, with
// nothing left ambiguous; and a reconcile then finds the ledger as stored.
func TestPlanDeletion_ResolvesEachCohortAfterBalances(t *testing.T) {
	runs := keptRuns()
	at := recordedAt.AddDate(0, 0, 16)
	for n := 1; n <= len(runs); n++ {
		for _, reason := range []CloseReason{ClosePrune, CloseDelete} {
			t.Run(fmt.Sprintf("%d balances, %s", n, reason), func(t *testing.T) {
				primary, w := primaryOf()
				l, w := balanced(t, AccrualLedger{Entries: []AccrualEntry{primary}}, w, runs[:n]...)
				reconcileClean(t, l, w, runs[n-1].at.Add(time.Hour), "before the deletion")

				// Delete one chunk of the upload's own, and the first chunk of
				// each balance.
				after := maps.Clone(w)
				delete(after, "shard-0/chunk-1.tar.zst")
				want := map[string]int64{primary.ID: 1000}
				for _, run := range runs[:n] {
					delete(after, fmt.Sprintf("shard-0/chunk-rebalance-%d.tar.zst", run.from))
					want[cohortOfRange(t, l, ChunkRange{From: run.from, To: run.from + 1}).ID] = run.sizes[0]
				}
				d, ok := deletionFrom("up-a", reason, w, after)
				require.True(t, ok)
				out, rep, err := planDeletion(l, d, at)
				require.NoError(t, err)
				assert.Empty(t, leftCodes(rep), "no entry is left ambiguous")
				got := map[string]int64{}
				for _, c := range rep.Closed {
					assert.Equal(t, DeletionPartial, c.Code)
					got[c.EntryID] = c.DeletedBytes
				}
				assert.Equal(t, want, got, "each entry closes what was deleted of it")
				reconcileClean(t, out, after, at.Add(time.Hour), "after the deletion")
			})
		}
	}
}

// TestPlanReconcile_ResolvesEachCohortAfterBalances: after one, two and three
// balances, a reconcile finds each cohort as stored, and corrects only the
// one whose chunk is gone.
func TestPlanReconcile_ResolvesEachCohortAfterBalances(t *testing.T) {
	runs := keptRuns()
	for n := 1; n <= len(runs); n++ {
		t.Run(fmt.Sprintf("%d balances", n), func(t *testing.T) {
			primary, w := primaryOf()
			l, w := balanced(t, AccrualLedger{Entries: []AccrualEntry{primary}}, w, runs[:n]...)
			at := runs[n-1].at.Add(time.Hour)
			reconcileClean(t, l, w, at, "as balanced")

			// The last balance's second chunk is deleted outside CargoShip.
			last := runs[n-1]
			gone := maps.Clone(w)
			delete(gone, fmt.Sprintf("shard-1/chunk-rebalance-%d.tar.zst", last.from+1))
			_, rep, err := planReconcile(l, ReconcileRequest{At: at, Listings: []ReconcileListing{
				listingAt(testLocation, map[string]ListedUpload{"up-a": gone.listed()})}}, testOpen, nil)
			require.NoError(t, err)
			assert.Empty(t, skipCodes(rep), "no shared_class")
			require.Equal(t, []ReconcileCode{ReconcileResized}, codesOf(rep))
			c := rep.Changes[0]
			assert.Equal(t, cohortOfRange(t, l, ChunkRange{From: last.from, To: last.from + 1}).ID, c.EntryID)
			assert.Equal(t, last.sizes[1], c.DeletedBytes)
			assert.Equal(t, last.sizes[0], c.ToBytes)
			assert.Equal(t, n, rep.Unchanged, "the upload's own entry and every other cohort")
			assert.Empty(t, rep.Unattributed)
		})
	}
}

// TestPlanReconcile_CountsAnOrphanInTheUploadsOwnEntry: the chunks of a
// balance whose manifest wasn't stored are in no entry's range, whether
// numbered above or below a balance that was: a reconcile counts them in the
// upload's own entry, and reports them.
func TestPlanReconcile_CountsAnOrphanInTheUploadsOwnEntry(t *testing.T) {
	for _, id := range []int64{499, 750, 1 << 39} {
		t.Run(fmt.Sprint(id), func(t *testing.T) {
			primary, w := primaryOf()
			l, w := balanced(t, AccrualLedger{Entries: []AccrualEntry{primary}}, w, keptRuns()[0])
			w["shard-3/chunk-rebalance-"+fmt.Sprint(id)+".tar.zst"] = chunkAt(id, 333)
			at := recordedAt.AddDate(0, 0, 11)
			out, rep, err := planReconcile(l, ReconcileRequest{At: at, Listings: []ReconcileListing{
				listingAt(testLocation, map[string]ListedUpload{"up-a": w.listed()})}}, testOpen, nil)
			require.NoError(t, err)
			assert.Empty(t, skipCodes(rep))
			require.Equal(t, []ReconcileCode{ReconcileResized}, codesOf(rep))
			assert.Equal(t, primary.ID, rep.Changes[0].EntryID, "the upload's own entry")
			assert.Equal(t, int64(2000+333), rep.Changes[0].ToBytes)
			assert.Equal(t, 1, rep.Unchanged, "the balance's cohort")
			require.Len(t, rep.Unattributed, 1)
			assert.Equal(t, ReconcileUnattributed{Location: testLocation, UploadID: "up-a", Bytes: 333, Objects: 1,
				Reason: rep.Unattributed[0].Reason}, rep.Unattributed[0])
			assert.Contains(t, rep.Unattributed[0].Reason, "counted in the upload's entry of its own data")
			reconcileClean(t, out, w, at.Add(time.Hour), "once counted")
		})
	}
}

// TestPlanReconcile_ABalanceBeforeCohortsIsTheUploadsOwn: an upload a
// release before v0.52.0 balanced has chunk-rebalance-N chunks and no
// cohort: they are its own entry's, with no shared_class, and so after a
// balance that records one.
func TestPlanReconcile_ABalanceBeforeCohortsIsTheUploadsOwn(t *testing.T) {
	primary := locatedEntry("a", "p", ia, 1800, 2000, 3)
	w := objects{"shard-0/chunk-0.tar.zst": own(1000), "shard-1/chunk-rebalance-1.tar.zst": chunkAt(1, 600),
		"shard-2/chunk-rebalance-2.tar.zst": chunkAt(2, 400)}
	l := AccrualLedger{Entries: []AccrualEntry{primary}}
	at := recordedAt.AddDate(0, 0, 5)
	reconcileClean(t, l, w, at, "balanced before v0.52.0")
	_, rep, err := planReconcile(l, ReconcileRequest{At: at, Listings: []ReconcileListing{
		listingAt(testLocation, map[string]ListedUpload{"up-a": w.listed()})}}, testOpen, nil)
	require.NoError(t, err)
	require.Len(t, rep.Unattributed, 1, "reported, not skipped")
	assert.Equal(t, int64(1000), rep.Unattributed[0].Bytes)

	// A balance now vacates one of the old balance's chunks.
	run := balanceRun{at: recordedAt.AddDate(0, 0, 10), from: 1 << 30, sizes: []int64{500}, vacate: []string{"shard-1/chunk-rebalance-1.tar.zst"}}
	r, w := rebalanceOf(t, w, run)
	l, brep := rebalance(t, l, r, run.at)
	require.NotNil(t, brep.Vacated)
	require.Equal(t, []DeletionCode{DeletionPartial}, closedCodes(*brep.Vacated))
	assert.Equal(t, primary.ID, brep.Vacated.Closed[0].EntryID, "the old balance's chunk is the upload's own")
	assert.Equal(t, int64(600), brep.Vacated.Closed[0].DeletedBytes)
	reconcileClean(t, l, w, run.at.Add(time.Hour), "and after a balance that records its cohort")
}

// TestPlanRebalance_Replay: a balance recorded twice (a save retried, a
// command run again with the same chunks) opens its entry once and closes
// what it vacated once.
func TestPlanRebalance_Replay(t *testing.T) {
	primary, w := primaryOf()
	at := recordedAt.AddDate(0, 0, 10)
	r, after := rebalanceOf(t, w, balanceRun{at: at, from: 500, sizes: []int64{600, 400}, vacate: []string{"shard-0/chunk-1.tar.zst"}})
	once, _ := rebalance(t, AccrualLedger{Entries: []AccrualEntry{primary}}, r, at)
	for _, again := range []time.Time{at, at.Add(time.Minute)} {
		twice, rep := rebalance(t, once, r, again)
		assert.True(t, rep.Present, "the entry is found")
		assert.Nil(t, rep.Opened)
		require.NotNil(t, rep.Vacated)
		assert.Empty(t, rep.Vacated.Closed, "nothing is closed again")
		assert.Equal(t, once.Entries, twice.Entries, "replayed at %s", again)
		reconcileClean(t, twice, after, again.Add(time.Hour), "after the replay")
	}
}

// TestPlanRebalance_OpensNothingItCantPlace: a balance of an upload with no
// open entry here, or with entries in two projects, opens nothing, and says
// why.
func TestPlanRebalance_OpensNothingItCantPlace(t *testing.T) {
	primary, w := primaryOf()
	at := recordedAt.AddDate(0, 0, 10)
	r, _ := rebalanceOf(t, w, balanceRun{at: at, from: 500, sizes: []int64{600, 400}})
	other := primary
	other.ID, other.Project, other.Class = "b", "q", config.StorageClassStandard
	other.MinDays = 0
	for name, entries := range map[string][]AccrualEntry{"none": nil, "two projects": {primary, other}} {
		t.Run(name, func(t *testing.T) {
			l, rep := rebalance(t, AccrualLedger{Entries: entries}, r, at)
			assert.Nil(t, rep.Opened)
			assert.NotEmpty(t, rep.NotOpened)
			assert.Len(t, l.Entries, len(entries))
		})
	}
}

// TestAccrualRebalance_ValidateRefusesNegativeRequests: a balance with any
// request count below zero, its STANDARD ones included, isn't recorded.
func TestAccrualRebalance_ValidateRefusesNegativeRequests(t *testing.T) {
	_, w := primaryOf()
	r, _ := rebalanceOf(t, w, balanceRun{at: recordedAt.AddDate(0, 0, 10), from: 500, sizes: []int64{600, 400}})
	_, _, err := r.validate()
	require.NoError(t, err)
	for name, set := range map[string]func(*AccrualRequests){
		"puts":           func(q *AccrualRequests) { q.Puts = -1 },
		"lists":          func(q *AccrualRequests) { q.Lists = -1 },
		"gets":           func(q *AccrualRequests) { q.Gets = -1 },
		"standard puts":  func(q *AccrualRequests) { q.StandardPuts = -1 },
		"standard gets":  func(q *AccrualRequests) { q.StandardGets = -1 },
		"retrieved size": func(q *AccrualRequests) { q.RetrievedBytes = -1 },
	} {
		bad := r
		set(&bad.Requests)
		_, _, err := bad.validate()
		assert.ErrorContains(t, err, "a negative request count", name)
	}
}

// TestAccrualEntry_ValidateChunks: only a balance's entry, or a reconcile's
// of its chunks, has a chunk range, a balance's always does, and neither
// counts towards the volume quota.
func TestAccrualEntry_ValidateChunks(t *testing.T) {
	base := locatedEntry("a", "p", ia, 0, 1000, 2)
	for _, tc := range []struct {
		name   string
		origin AccrualOrigin
		chunks *ChunkRange
		raw    int64
		ok     bool
	}{
		{"a balance's", AccrualRebalanced, &ChunkRange{From: 5, To: 6}, 0, true},
		{"a reconcile's of a cohort", AccrualReconciled, &ChunkRange{From: 5, To: 5}, 0, true},
		{"a record's own", AccrualFromRecord, nil, 1800, true},
		{"a balance's with none", AccrualRebalanced, nil, 0, false},
		{"a record's with one", AccrualFromRecord, &ChunkRange{From: 5, To: 6}, 1800, false},
		{"a backward range", AccrualRebalanced, &ChunkRange{From: 6, To: 5}, 0, false},
		{"a negative range", AccrualRebalanced, &ChunkRange{From: -1, To: 5}, 0, false},
		{"raw bytes on a cohort", AccrualRebalanced, &ChunkRange{From: 5, To: 6}, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := base
			e.Origin, e.Chunks, e.RawBytes = tc.origin, tc.chunks, tc.raw
			if err := e.Validate(); tc.ok {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

// TestAccrualDeletion_ValidateChunks: a deletion's balance chunks are a
// subset of what it gives by class.
func TestAccrualDeletion_ValidateChunks(t *testing.T) {
	classes := map[string]DeletedClass{string(ia): {DeletedBytes: 100, DeletedObjects: 1, RemainingBytes: 50, RemainingObjects: 1}}
	chunk := func(id, bytes int64, class string, deleted bool) DeletedChunk {
		return DeletedChunk{ListedChunk: ListedChunk{ID: id, Class: class, Bytes: bytes}, Deleted: deleted}
	}
	for _, tc := range []struct {
		name   string
		chunks []DeletedChunk
		ok     bool
	}{
		{"within", []DeletedChunk{chunk(1, 100, string(ia), true), chunk(2, 50, string(ia), false)}, true},
		{"more deleted than given", []DeletedChunk{chunk(1, 101, string(ia), true)}, false},
		{"more left than given", []DeletedChunk{chunk(1, 30, string(ia), false), chunk(2, 30, string(ia), false)}, false},
		{"in a class not given", []DeletedChunk{chunk(1, 10, "STANDARD", false)}, false},
		{"a negative id", []DeletedChunk{chunk(-1, 10, string(ia), true)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := partialDeletion("up-a", ClosePrune, classes)
			d.Chunks = tc.chunks
			if _, _, err := d.validate(); tc.ok {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
	d := wholeDeletion("up-a")
	d.Chunks = []DeletedChunk{chunk(1, 10, string(ia), true)}
	_, _, err := d.validate()
	assert.Error(t, err, "a whole deletion gives no chunks")
}
