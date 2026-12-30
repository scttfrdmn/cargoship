package cost

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #3083: a balance is recorded once its manifest is stored, after every new
// chunk, and its entry started at that record, so the storage S3 billed from
// the first new chunk's store to the record was booked by no entry, erring
// low by the balance's run times the chunks' rate. Given when the balance
// first stored a new chunk (AccrualRebalance.StoredFrom), the entry books
// its whole size from then, as an upload's does from its run's first store
// (#3011), with its minimum and requests at the record (Resumed), which no
// release before v0.57.0 reads (format 3).

// TestPlanRebalance_BooksTheNewChunksFromTheirFirstStore: the new chunks'
// entry starts when the balance first stored one, books its whole size
// from then, and is recorded at the balance's record: its minimum, its
// requests, and what asks when it was opened (a deletion's openedSince,
// --min-age) count from the record. It is format 3. The chunk the balance
// vacated closes as before, and a reconcile finds the ledger as S3 stores
// it.
func TestPlanRebalance_BooksTheNewChunksFromTheirFirstStore(t *testing.T) {
	primary, w := primaryOf()
	at := recordedAt.AddDate(0, 0, 10)
	first := at.Add(-2 * time.Hour)
	r, after := rebalanceOf(t, w, balanceRun{at: at, from: 500, sizes: []int64{600, 400}, vacate: []string{"shard-0/chunk-1.tar.zst"}})
	r.StoredFrom = first
	l, rep := rebalance(t, AccrualLedger{Entries: []AccrualEntry{primary}}, r, at)

	require.NotNil(t, rep.Opened, "%+v", rep)
	assert.Equal(t, at, rep.At, "recorded at the balance's record")
	e := cohortOfRange(t, l, ChunkRange{From: 500, To: 501})
	assert.Equal(t, first, e.Start, "from the balance's first store")
	assert.Equal(t, first, e.AccrueFrom)
	if assert.NotNil(t, e.Resumed, "recorded at the balance's record") {
		assert.Equal(t, AccrualResumed{At: at, StoredBytes: 1000, Objects: 2}, *e.Resumed, "its whole size, from its first store")
	}
	assert.Equal(t, at, e.recordedAt())
	assert.Equal(t, at.AddDate(0, 0, 30), e.minimumEnd(), "its minimum from the record, which errs high")
	assert.Equal(t, 3, e.format(), "which no earlier release reads")

	month := e.monthly(1000, 2)
	months := storageMonths(first, at)
	assertAmount(t, month.ListCost*months, month.NetCost*months, e.Cost(first, at).Storage, "the new chunks' storage before the record")
	assert.Zero(t, e.Cost(first, at).Requests.ListCost, "no requests before the record")
	assert.Equal(t, e.OneTime, e.Cost(at, at.Add(time.Hour)).Requests, "the balance's requests at the record")
	assert.True(t, e.openedSince(at, nil), "opened at the record, from the listing after the balance")
	assert.False(t, e.openedSince(at.Add(time.Second), nil))

	p := entryByID(t, l, primary.ID)
	require.Len(t, p.Closes, 1, "the chunk it vacated closes as before")
	assert.Equal(t, at, p.Closes[0].At)
	reconcileClean(t, l, after, at.Add(time.Hour), "after the balance")
}

// TestPlanRebalance_ABalanceWithNoEarlierFirstStoreStartsAtItsRecord: a
// balance that gives no first store, or one not before its record, as a
// clock that went back can give, opens its entry at the record, as before
// #3083, with no Resumed, and of the format it was.
func TestPlanRebalance_ABalanceWithNoEarlierFirstStoreStartsAtItsRecord(t *testing.T) {
	at := recordedAt.AddDate(0, 0, 10)
	for name, first := range map[string]time.Time{"none": {}, "at its record": at, "after its record": at.Add(time.Minute)} {
		t.Run(name, func(t *testing.T) {
			primary, w := primaryOf()
			r, _ := rebalanceOf(t, w, balanceRun{at: at, from: 500, sizes: []int64{600, 400}})
			r.StoredFrom = first
			l, _ := rebalance(t, AccrualLedger{Entries: []AccrualEntry{primary}}, r, at)
			e := cohortOfRange(t, l, ChunkRange{From: 500, To: 501})
			assert.Equal(t, at, e.Start)
			assert.Nil(t, e.Resumed)
			assert.Equal(t, 1, e.format())
			assert.Equal(t, 1, docFormat(accrualDoc{Entries: l.Entries}), "nor is the ledger")
		})
	}
}

// TestManager_RecordRebalanceDatesItsFirstStoreOnTheStoresClock: the record
// is dated by the budget store's clock, this host's less the skew the last
// read measured, and the first store, which the balance gives on this
// host's, is moved onto it with the same skew, so the two are on one clock,
// and the entry books the balance's run, however far this host's clock is
// from the store's.
func TestManager_RecordRebalanceDatesItsFirstStoreOnTheStoresClock(t *testing.T) {
	store, _ := localTestStore(t)
	primary, w := primaryOf()
	seedAccrual(t, store, primary)
	m := testManager(t, store, nil)
	local := recordedAt.AddDate(0, 0, 10)
	pinAccrualClock(t, m, local)
	const skew = -90 * time.Minute // the store's clock behind this host's by more than the run
	b := m.accrualBook()
	b.mu.Lock()
	b.skew = skew
	b.mu.Unlock()

	r, _ := rebalanceOf(t, w, balanceRun{at: local, from: 500, sizes: []int64{600, 400}})
	r.StoredFrom = local.Add(-10 * time.Minute)
	rep, err := m.RecordRebalance(context.Background(), r)
	require.NoError(t, err)
	require.NotNil(t, rep.Opened, "%+v", rep)
	assert.Equal(t, local.Add(skew), rep.At, "the store's time")
	e := storedEntry(t, store, rep.Opened.EntryID)
	assert.Equal(t, local.Add(-10*time.Minute).Add(skew), e.Start, "the first store, on the store's clock")
	if assert.NotNil(t, e.Resumed) {
		assert.Equal(t, rep.At, e.Resumed.At)
	}
}
