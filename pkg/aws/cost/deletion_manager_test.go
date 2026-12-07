package cost

import (
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestManager_RecordDeletion: a deletion's closes are saved, dated at the
// store's time, on either store, and a later load reads them. The same
// deletion again closes nothing more, and writes nothing (#1473).
func TestManager_RecordDeletion(t *testing.T) {
	ctx := context.Background()
	start := time.Now().UTC().AddDate(0, 0, -10).Truncate(time.Second)
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	e.Start, e.AccrueFrom = start, start
	for name, store := range map[string]func(t *testing.T) BudgetStore{
		"local": func(t *testing.T) BudgetStore { s, _ := localTestStore(t); return s },
		"s3":    func(t *testing.T) BudgetStore { isolateBudgetStore(t); return newTestS3Store(newFakeS3()) },
	} {
		t.Run(name, func(t *testing.T) {
			s := store(t)
			seedAccrual(t, s, e)
			m := testManager(t, s, nil)
			before := time.Now().UTC()
			rep, err := m.RecordDeletion(ctx, wholeDeletion(e.UploadID))
			require.NoError(t, err)
			require.Equal(t, []DeletionCode{DeletionClosed}, closedCodes(rep))
			assert.True(t, rep.Written)
			assert.Positive(t, rep.Closed[0].EarlyDeletion.NetCost, "within GLACIER_IR's 90 days")
			assert.WithinRange(t, rep.At, before.Add(-time.Minute), time.Now().UTC().Add(time.Minute), "the store's time")

			got := storedEntry(t, s, e.ID)
			require.Len(t, got.Closes, 1)
			assert.Equal(t, rep.Closed[0].CloseID, got.Closes[0].ID)
			assert.Equal(t, CloseDelete, got.Closes[0].Reason)
			assert.Equal(t, rep.At, got.Closes[0].At.UTC())

			rep, err = testManager(t, s, nil).RecordDeletion(ctx, wholeDeletion(e.UploadID))
			require.NoError(t, err)
			assert.Empty(t, rep.Closed)
			assert.False(t, rep.Written, "nothing to close, nothing written")
			assert.Len(t, storedEntry(t, s, e.ID).Closes, 1)
		})
	}
}

// TestManager_RecordDeletionReplansOnAFreshRead: a deletion whose save loses
// to another writer's plans again on the fresh read. A close another writer
// saved meanwhile is seen, and the entry isn't closed a second time.
func TestManager_RecordDeletionReplansOnAFreshRead(t *testing.T) {
	start := time.Now().UTC().AddDate(0, 0, -10).Truncate(time.Second)
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	e.Start, e.AccrueFrom = start, start
	other := AccrualClose{ID: "scuttled", At: time.Now().UTC().Add(-time.Hour), Whole: true, Reason: CloseScuttle}
	store, _ := localTestStore(t)
	seedAccrual(t, store, e)
	m := testManager(t, store, nil)
	m.accrual.store = interleavingStore{accrualStore: m.accrual.store, done: &atomic.Bool{}, change: func(l AccrualLedger) AccrualLedger {
		for i := range l.Entries {
			if l.Entries[i].ID == e.ID {
				l.Entries[i].Closes = append(l.Entries[i].Closes, other)
			}
		}
		return l
	}}

	rep, err := m.RecordDeletion(context.Background(), wholeDeletion(e.UploadID))
	require.NoError(t, err)
	assert.Empty(t, rep.Closed, "the fresh read has it closed")
	assert.False(t, rep.Written)
	assert.Equal(t, []AccrualClose{other}, storedEntry(t, store, e.ID).Closes, "closed once, by the other writer")
}

// TestManager_RecordDeletionAfterAReconcile: a prune deletes 4 of 10 GiB of
// GLACIER_IR, a reconcile lists what it left and corrects the entry to 6
// GiB, and then the prune records itself, as a call site does. The entry
// is already what the prune left, so the deletion closes nothing, and the 4
// GiB's minimum is booked once, by the reconcile (#1913 review, I-1).
func TestManager_RecordDeletionAfterAReconcile(t *testing.T) {
	ctx := context.Background()
	start := time.Now().UTC().AddDate(0, 0, -10).Truncate(time.Second)
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, 10*gib, 10*gib, 10)
	e.Start, e.AccrueFrom = start, start
	store, _ := localTestStore(t)
	seedAccrual(t, store, e)
	m := testManager(t, store, nil)

	at := m.ReconcileSnapshot()
	rec, err := m.Reconcile(ctx, ReconcileRequest{At: at, MinAge: DefaultReconcileMinAge, Listings: []ReconcileListing{
		listingAt(testLocation, map[string]ListedUpload{e.UploadID: storedUpload(dataIn("GLACIER_IR", 6*gib, 6))}),
	}}, true)
	require.NoError(t, err)
	require.Equal(t, []ReconcileCode{ReconcileResized}, codesOf(rec))

	rep, err := m.RecordDeletion(ctx, partialDeletion(e.UploadID, ClosePrune, map[string]DeletedClass{
		"GLACIER_IR": {DeletedBytes: 4 * gib, DeletedObjects: 4, RemainingBytes: 6 * gib, RemainingObjects: 6},
	}))
	require.NoError(t, err)
	assert.Empty(t, rep.Closed)
	assert.Equal(t, []DeletionCode{DeletionMeasured}, leftCodes(rep))
	assert.False(t, rep.Written)
	got := storedEntry(t, store, e.ID)
	require.Len(t, got.Closes, 1, "the reconcile's correction only")
	want := earlyDeletionOf(e, 4*gib, 4, at)
	assertAmount(t, want.ListCost, want.NetCost, got.earlyDeletionBooked(), "the 4 GiB's rest of the minimum, once")
}

// TestManager_RecordDeletionRefuses: a ledger this build can't read is
// neither planned nor written, and a deletion that doesn't say what it
// deleted is refused before the store is read.
func TestManager_RecordDeletionRefuses(t *testing.T) {
	store, sibling := localTestStore(t)
	require.NoError(t, os.WriteFile(sibling, []byte(`{"format": 2}`), 0o600))
	m := testManager(t, store, nil)
	_, err := m.RecordDeletion(context.Background(), wholeDeletion("up-a"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the accrual ledger can't be used")
	data, err := os.ReadFile(sibling)
	require.NoError(t, err)
	assert.Equal(t, `{"format": 2}`, string(data), "kept as found")

	bad := wholeDeletion("up-a")
	bad.Location = ""
	_, err = m.RecordDeletion(context.Background(), bad)
	assert.ErrorContains(t, err, "no location")
}
