package cost

import (
	"fmt"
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
			err := saveMergedUntil(s, d, c.wait, c.now)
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
		m, err := NewManager(testCostConfig(), aws.Config{}, nil)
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
	}, c.wait, c.now)
	require.ErrorIs(t, err, ErrBudgetStoreConflict, "it fails loudly")
	assert.Equal(t, 31, attempts)
	assert.Equal(t, 30, c.waits, "it backs off between attempts, not after the last")
	assert.Contains(t, err.Error(), "accrual ledger kept changing across 31 save attempts in 30s")
}
