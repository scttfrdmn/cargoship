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

// seedAccrual writes entries as the store's accrual ledger.
func seedAccrual(t *testing.T, store BudgetStore, entries ...AccrualEntry) {
	t.Helper()
	a := accrualStoreFor(store)
	r, err := a.loadAccrual()
	require.NoError(t, err)
	l := r.ledger.clone()
	l.Entries = append(l.Entries, entries...)
	require.NoError(t, a.saveAccrual(l, r.token))
}

// storedEntry is the entry id as the store holds it, read by a new Manager.
func storedEntry(t *testing.T, store BudgetStore, id string) AccrualEntry {
	t.Helper()
	return entryByID(t, testManager(t, store, nil).AccrualLedger(), id)
}

// goneRequest is a reconcile of testLocation, which lists nothing, at at.
func goneRequest(at time.Time) ReconcileRequest {
	return ReconcileRequest{At: at, MinAge: DefaultReconcileMinAge, Listings: []ReconcileListing{listingAt(testLocation, nil)}}
}

// TestManager_ReconcileWritesOnlyWithApply: a reconcile without apply
// writes nothing; with it, it writes its closes, which a later load reads;
// and a second run that finds the ledger agreeing writes nothing (#1477).
func TestManager_ReconcileWritesOnlyWithApply(t *testing.T) {
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Second)
	e := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	e.Start, e.AccrueFrom = at.AddDate(0, 0, -3), at.AddDate(0, 0, -3)
	for name, store := range map[string]func(t *testing.T) BudgetStore{
		"local": func(t *testing.T) BudgetStore { s, _ := localTestStore(t); return s },
		"s3":    func(t *testing.T) BudgetStore { isolateBudgetStore(t); return newTestS3Store(newFakeS3()) },
	} {
		t.Run(name, func(t *testing.T) {
			s := store(t)
			seedAccrual(t, s, e)
			m := testManager(t, s, nil)

			rep, err := m.Reconcile(ctx, goneRequest(at), false)
			require.NoError(t, err)
			assert.Equal(t, []ReconcileCode{ReconcileGone}, codesOf(rep))
			assert.False(t, rep.Apply)
			assert.False(t, rep.Written)
			assert.Empty(t, storedEntry(t, s, e.ID).Closes, "a dry run writes nothing")

			rep, err = m.Reconcile(ctx, goneRequest(at), true)
			require.NoError(t, err)
			require.Equal(t, []ReconcileCode{ReconcileGone}, codesOf(rep))
			assert.True(t, rep.Written)
			got := storedEntry(t, s, e.ID)
			require.Len(t, got.Closes, 1)
			assert.Equal(t, rep.Changes[0].CloseID, got.Closes[0].ID)
			assert.Equal(t, at, got.Closes[0].At.UTC())

			rep, err = testManager(t, s, nil).Reconcile(ctx, goneRequest(at.Add(time.Hour)), true)
			require.NoError(t, err)
			assert.Empty(t, rep.Changes)
			assert.True(t, rep.Apply)
			assert.False(t, rep.Written, "nothing to change, nothing written")
			assert.Len(t, storedEntry(t, s, e.ID).Closes, 1)
		})
	}
}

// interleavingStore lets another writer's change in before its first save,
// which it then refuses as a conflict.
type interleavingStore struct {
	accrualStore
	done   *atomic.Bool
	change func(AccrualLedger) AccrualLedger
}

func (s interleavingStore) saveAccrual(l AccrualLedger, tok Token) error {
	if s.done.CompareAndSwap(false, true) {
		r, err := s.loadAccrual()
		if err != nil {
			return err
		}
		if err := s.accrualStore.saveAccrual(s.change(r.ledger.clone()), r.token); err != nil {
			return err
		}
		return ErrBudgetStoreConflict
	}
	return s.accrualStore.saveAccrual(l, tok)
}

// TestManager_ReconcileReplansOnAFreshRead: a reconcile whose save loses to
// another writer's plans again on the fresh read. A delete that closed the
// upload meanwhile is seen, and the upload isn't closed a second time.
func TestManager_ReconcileReplansOnAFreshRead(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	e := locatedEntry("a", "p", config.StorageClassGlacierIR, gib, gib, 1)
	e.Start, e.AccrueFrom = at.AddDate(0, 0, -3), at.AddDate(0, 0, -3)
	deleted := AccrualClose{ID: "del", At: at.Add(-time.Hour), Whole: true, Reason: CloseDelete}
	store, _ := localTestStore(t)
	seedAccrual(t, store, e)
	m := testManager(t, store, nil)
	m.accrual.store = interleavingStore{accrualStore: m.accrual.store, done: &atomic.Bool{}, change: func(l AccrualLedger) AccrualLedger {
		for i := range l.Entries {
			if l.Entries[i].ID == e.ID {
				l.Entries[i].Closes = append(l.Entries[i].Closes, deleted)
			}
		}
		return l
	}}

	rep, err := m.Reconcile(context.Background(), goneRequest(at), true)
	require.NoError(t, err)
	assert.Empty(t, rep.Changes, "the fresh read has it closed")
	assert.False(t, rep.Written)
	assert.Equal(t, []AccrualClose{deleted}, storedEntry(t, store, e.ID).Closes, "closed once, by the delete")
}

// TestManager_ReconcileRefusesALedgerItCantUse: a ledger this build can't
// read (a newer format's) is neither planned nor written.
func TestManager_ReconcileRefusesALedgerItCantUse(t *testing.T) {
	store, sibling := localTestStore(t)
	require.NoError(t, os.WriteFile(sibling, []byte(`{"format": 2}`), 0o600))
	m := testManager(t, store, nil)
	for _, apply := range []bool{false, true} {
		_, err := m.Reconcile(context.Background(), goneRequest(time.Now()), apply)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "can't be reconciled")
	}
	data, err := os.ReadFile(sibling)
	require.NoError(t, err)
	assert.Equal(t, `{"format": 2}`, string(data), "kept as found")
}

// TestManager_ReconcileLocations: the locations of a project's open
// entries, each once in one form; a closed entry's isn't listed.
func TestManager_ReconcileLocations(t *testing.T) {
	store, _ := localTestStore(t)
	a := locatedEntry("a", "p", config.StorageClassStandard, gib, gib, 1)
	b := locatedEntry("b", "p", config.StorageClassStandard, gib, gib, 1)
	b.Location = testLocation + "/"
	closed := locatedEntry("c", "p", config.StorageClassStandard, gib, gib, 1)
	closed.Location = "s3://closed"
	closed.Closes = []AccrualClose{{ID: "x", At: day(2027, 2, 1), Whole: true, Reason: CloseDelete}}
	other := locatedEntry("d", "q", config.StorageClassStandard, gib, gib, 1)
	other.Location = "s3://other/x"
	unlocated := locatedEntry("e", "p", config.StorageClassStandard, gib, gib, 1)
	unlocated.Location = ""
	seedAccrual(t, store, a, b, closed, other, unlocated)
	m := testManager(t, store, nil)
	assert.Equal(t, []string{testLocation}, m.ReconcileLocations("p"))
	assert.Equal(t, []string{testLocation, "s3://other/x"}, m.ReconcileLocations(""))
}
