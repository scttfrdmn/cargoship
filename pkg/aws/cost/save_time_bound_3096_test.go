package cost

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// testSaveClock is a fake clock for a merge save's bound (#3096). Only its
// wait moves it, by step each time, so a test spends no real time backing
// off, and the bound reads the time the backoffs would have taken.
type testSaveClock struct {
	at    time.Time
	step  time.Duration
	waits int
}

// newTestSaveClock is a testSaveClock that each wait moves on by step.
func newTestSaveClock(step time.Duration) *testSaveClock {
	return &testSaveClock{at: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC), step: step}
}

// wait moves the clock on by its step.
func (c *testSaveClock) wait(int) { c.at = c.at.Add(c.step); c.waits++ }

// now is the clock's time.
func (c *testSaveClock) now() time.Time { return c.at }

// conflictingStore is a BudgetStore whose every Save loses to another
// writer's, as one that other writers keep changing does.
type conflictingStore struct {
	BudgetStore
	saves int
}

// Save writes nothing, and conflicts.
func (s *conflictingStore) Save(LedgerState, Token) error {
	s.saves++
	return fmt.Errorf("save budget store: %w", ErrBudgetStoreConflict)
}

// TestSaveMerged_KeepsTryingForItsTime pins #3096: a save gave up after 8
// attempts, however little time they took, so it failed once 8 other saves
// landed while it retried. It keeps trying until 30 s have passed, by its
// clock, making 8 attempts at least, and then fails loudly, naming how many
// attempts it made and how long it tried.
func TestSaveMerged_KeepsTryingForItsTime(t *testing.T) {
	isolateBudgetStore(t)
	d := diffLedger(fingerprintLedger(LedgerState{}), LedgerState{
		ProjectBudgets: map[string]config.ProjectBudget{"p": {ProjectID: "p", MaxBudget: 10}},
	})
	for _, tc := range []struct {
		name     string
		step     time.Duration
		attempts int
		took     string
	}{
		{"until 30 s have passed", time.Second, 31, "30s"},
		{"8 attempts at least", time.Hour, 8, "7h0m0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &conflictingStore{BudgetStore: localStore{}}
			c := newTestSaveClock(tc.step)
			err := saveMergedWithin(context.Background(), s, d, c.wait, newMergeSaveDeadline(c.now, nil))
			require.ErrorIs(t, err, ErrBudgetStoreConflict, "it fails loudly")
			assert.Equal(t, tc.attempts, s.saves)
			assert.Equal(t, tc.attempts-1, c.waits, "it backs off between attempts, not after the last")
			assert.Contains(t, err.Error(), fmt.Sprintf("kept changing across %d save attempts in %s", tc.attempts,
				tc.took))
		})
	}
}

// lockstep holds a test's writers to rounds: each read of the store returns
// only once every writer still saving has read in that round. So no writer
// writes in a round before every other has read, and of each round's saves
// one is written and every other loses: at worst, as many writers finishing
// at once on one store do.
type lockstep struct {
	mu     sync.Mutex
	cond   *sync.Cond
	active int // the writers still saving
	loaded int // of them, those that have read in this round
	round  int
	// saving takes the writers' saves one at a time, so none waits out
	// the local store's lock polling for another's: a round's first save
	// is written all the same, and every other loses to it.
	saving sync.Mutex
}

// newLockstep is a lockstep of n writers.
func newLockstep(n int) *lockstep {
	l := &lockstep{active: n}
	l.cond = sync.NewCond(&l.mu)
	return l
}

// arrive waits until every writer still saving has read in this round.
func (l *lockstep) arrive() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loaded++
	r := l.round
	l.releaseLocked()
	for l.round == r {
		l.cond.Wait()
	}
}

// leave drops a writer whose save has returned.
func (l *lockstep) leave() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active--
	l.releaseLocked()
}

// releaseLocked ends the round once every writer still saving has read in it.
func (l *lockstep) releaseLocked() {
	if l.loaded > 0 && l.loaded >= l.active {
		l.round++
		l.loaded = 0
		l.cond.Broadcast()
	}
}

// lockstepStore is the store of one writer held to l's rounds.
type lockstepStore struct {
	BudgetStore
	l *lockstep
}

// Load reads the store, then waits for the round's other reads.
func (s lockstepStore) Load() (LedgerState, Token, error) {
	state, tok, err := s.BudgetStore.Load()
	s.l.arrive()
	return state, tok, err
}

// Save saves, one writer's at a time.
func (s lockstepStore) Save(state LedgerState, tok Token) error {
	s.l.saving.Lock()
	defer s.l.saving.Unlock()
	return s.BudgetStore.Save(state, tok)
}

// TestSaveMerged_ManyWritersAtOnce pins #3096: 32 uploads finishing at once
// on one local store, each saving once. In lockstep, each round writes one
// save and every other loses, so the last written loses 31 attempts; a save
// gave up after 8, so 24 of the 32 failed. Each keeps trying for 30 s now, on
// a clock that only its backoff moves, as far as the longest backoff each
// time, so every one is written, once.
func TestSaveMerged_ManyWritersAtOnce(t *testing.T) {
	isolateBudgetStore(t)
	const writers = 32
	seedLedger(t, localStore{}, 1)

	l := newLockstep(writers)
	mgrs := make([]*Manager, writers)
	clocks := make([]*testSaveClock, writers)
	for i := range mgrs {
		// Each says the store is busy, once its backoffs pass 5 s.
		m, err := NewManager(testCostConfig(), aws.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		require.NoError(t, err)
		clocks[i] = newTestSaveClock(mergeSaveMaxWait)
		m.saveWait, m.saveClock = clocks[i].wait, clocks[i].now
		m.store = lockstepStore{BudgetStore: localStore{}, l: l}
		recordN(m, fmt.Sprintf("w%d", i), 1)
		mgrs[i] = m
	}
	var wg sync.WaitGroup
	errs := make([]error, writers)
	for i, m := range mgrs {
		wg.Add(1)
		go func(i int, m *Manager) {
			defer wg.Done()
			defer l.leave()
			errs[i] = m.saveState()
		}(i, m)
	}
	wg.Wait()
	failed := 0
	for _, err := range errs {
		if err != nil {
			failed++
		}
	}
	require.Zero(t, failed, "every save is written: %v", errs)

	most := 0
	for _, c := range clocks {
		most = max(most, c.waits)
	}
	assert.Equal(t, writers-1, most, "the last written lost to every other")
	stored, _, err := localStore{}.Load()
	require.NoError(t, err)
	assert.Len(t, stored.Records, 1+writers, "each written once")
	got, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	assert.InDelta(t, float64(1+writers), got.GetReporter().GetProjectCosts("p"), 1e-6)
}

// TestSaveAccrualMerged_KeepsTryingForItsTime is TestSaveMerged_KeepsTryingForItsTime
// for the accrual ledger's save (#3096), which gave up after 8 attempts too:
// an s3:// store whose every conditional put loses.
func TestSaveAccrualMerged_KeepsTryingForItsTime(t *testing.T) {
	f := newFakeS3()
	store := newTestS3Store(f).accrualStore().(*s3AccrualStore)
	for _, key := range store.keys() {
		f.alwaysFail412[key] = true
	}
	c := newTestSaveClock(time.Second)
	attempts := 0
	_, err := saveAccrualMerged(store, nil, func(accrualRead, int) (AccrualLedger, error) {
		attempts++
		return testLedger(t), nil
	}, c.wait, newMergeSaveDeadline(c.now, nil))
	require.ErrorIs(t, err, ErrBudgetStoreConflict, "it fails loudly")
	assert.Equal(t, 31, attempts)
	assert.Equal(t, 30, c.waits, "it backs off between attempts, not after the last")
	assert.Contains(t, err.Error(), "accrual ledger kept changing across 31 save attempts in 30s")
}

// cancelingStore is a conflictingStore that ends its context at its first
// Save, as a signal or a caller that gives up does while it retries.
type cancelingStore struct {
	conflictingStore
	cancel context.CancelFunc
}

// Save ends the context, and conflicts.
func (s *cancelingStore) Save(state LedgerState, tok Token) error {
	s.cancel()
	return s.conflictingStore.Save(state, tok)
}

// TestSaveMerged_StopsWhenItsContextEnds pins the #3096 review, round 1, 1:
// the save ignored its store's context, and its backoff was a plain sleep,
// so a signal or a cancelled caller waited out the 30 s bound. Once the
// context has ended it makes no further attempt, and says why.
func TestSaveMerged_StopsWhenItsContextEnds(t *testing.T) {
	isolateBudgetStore(t)
	d := diffLedger(fingerprintLedger(LedgerState{}), LedgerState{
		ProjectBudgets: map[string]config.ProjectBudget{"p": {ProjectID: "p", MaxBudget: 10}},
	})
	t.Run("on the fake clock", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s := &conflictingStore{BudgetStore: localStore{}}
		c := newTestSaveClock(time.Second)
		wait := func(attempt int) {
			c.wait(attempt)
			if attempt == 3 {
				cancel()
			}
		}
		err := saveMergedWithin(ctx, s, d, wait, newMergeSaveDeadline(c.now, nil))
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, err, ErrBudgetStoreConflict, "it names what it lost to")
		assert.Equal(t, 3, s.saves, "no attempt once the context ended")
		assert.Contains(t, err.Error(), "after 3 save attempts in 3s")
	})
	t.Run("with its own backoff, at once", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s := &cancelingStore{conflictingStore: conflictingStore{BudgetStore: localStore{}}, cancel: cancel}
		done := make(chan error, 1)
		go func() { done <- saveMergedWithin(ctx, s, d, nil, nil) }()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, 1, s.saves)
		case <-time.After(5 * time.Second):
			t.Fatal("the save kept trying after its context ended")
		}
	})
	t.Run("a Manager's, on its store's context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f := newFakeS3()
		f.alwaysFail412[".cargoship/projects/p.json"] = true
		m := testManager(t, newS3Store(ctx, f, "test-bucket", ".cargoship/", nil), nil)
		c := newTestSaveClock(time.Second)
		m.saveClock = c.now
		m.saveWait = func(attempt int) {
			c.wait(attempt)
			if attempt == 2 {
				cancel()
			}
		}
		require.ErrorIs(t, m.SetProjectBudget("p", 10, 0, 0, 0), context.Canceled)
		assert.Equal(t, 2, f.putCount[".cargoship/projects/p.json"], "no attempt once the store's context ended")
	})
}

// contendedRecordStore is a local store whose ledger's first losses saves
// lose to another writer's, and, with accrualLoses, every save of its
// accrual ledger does.
type contendedRecordStore struct {
	localStore
	losses       int
	saves        int
	accrualLoses bool
	accrualSaves int
}

// Save conflicts for the first losses saves, and then saves.
func (s *contendedRecordStore) Save(state LedgerState, tok Token) error {
	s.saves++
	if s.saves <= s.losses {
		return fmt.Errorf("save budget store: %w", ErrBudgetStoreConflict)
	}
	return s.localStore.Save(state, tok)
}

// accrualStore is the local store's accrual ledger, whose saves s counts.
func (s *contendedRecordStore) accrualStore() accrualStore {
	return &contendedAccrual{accrualStore: s.localStore.accrualStore(), s: s}
}

// contendedAccrual is a contendedRecordStore's accrual ledger.
type contendedAccrual struct {
	accrualStore
	s *contendedRecordStore
}

// saveAccrual conflicts when the store's accrual saves lose, and saves
// otherwise.
func (a *contendedAccrual) saveAccrual(l AccrualLedger, tok Token) error {
	a.s.accrualSaves++
	if a.s.accrualLoses {
		return fmt.Errorf("save accrual ledger: %w", ErrBudgetStoreConflict)
	}
	return a.accrualStore.saveAccrual(l, tok)
}

// TestRecordCompletedUpload_SavesWithinOneDeadline pins the #3096 review,
// round 1, 2: a record saves its ledger and then its accrual entries, each
// for up to 30 s, and tries the two once more when the first fails, so a
// store that kept changing held it for up to 2 minutes, saying nothing. Its
// saves share one deadline, and say once that the store is busy.
func TestRecordCompletedUpload_SavesWithinOneDeadline(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name                string
		losses              int
		accrualLoses        bool
		saves, accrualSaves int
		err                 string
	}{
		{"its ledger's save keeps losing", 1 << 30, false, 31, 0, "kept changing across 31 save attempts in 30s"},
		// 11 attempts take the first 10 s, and its entries' save the rest.
		{"its entries' save keeps losing", 10, true, 11, 21, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, _ := localTestStore(t)
			store := &contendedRecordStore{localStore: base, losses: tc.losses, accrualLoses: tc.accrualLoses}
			var log bytes.Buffer
			m := testManager(t, store, &log)
			c := newTestSaveClock(time.Second)
			start := c.now()
			m.saveWait, m.saveClock = c.wait, c.now
			err := m.RecordCompletedUploadPriced(ctx, ctx, "up-1", []ClassUsage{{StorageClass: config.StorageClassStandard,
				SizeBytes: 10 * gib, Objects: 1, Location: "s3://b/p"}}, "us-east-1", "up-1", "p", nil)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
			} else {
				require.NoError(t, err, "an entries' save that fails is warned of")
			}
			assert.Equal(t, mergeSaveBudget, c.now().Sub(start), "it tried for one deadline in all")
			assert.Equal(t, tc.saves, store.saves)
			assert.Equal(t, tc.accrualSaves, store.accrualSaves)
			assert.Equal(t, 1, strings.Count(log.String(), "budget store is busy"), "it said once that the store was busy")
		})
	}
}
