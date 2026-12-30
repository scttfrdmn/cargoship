package cost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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

// errSlowDown is an S3 503 the SDK's own retries didn't clear.
var errSlowDown = errors.New("api error SlowDown: Please reduce your request rate, StatusCode: 503")

// losing is a contendedRecordStore's ledger whose first n saves lose to
// another writer's, each taking takes.
func losing(n int, takes time.Duration) func(int) (time.Duration, error) {
	return func(save int) (time.Duration, error) {
		if save <= n {
			return takes, fmt.Errorf("save budget store: %w", ErrBudgetStoreConflict)
		}
		return 0, nil
	}
}

// contendedRecordStore is a local store whose ledger's saves do what ledger
// says of each, by its number from 1: how long it takes, on clock, and the
// error it fails with, nil to save. The first accrualLosses saves of its
// accrual ledger lose to another writer's.
type contendedRecordStore struct {
	localStore
	clock         *testSaveClock
	ledger        func(save int) (time.Duration, error)
	saves         int
	accrualLosses int
	accrualSaves  int
}

// Save does what s.ledger says of it.
func (s *contendedRecordStore) Save(state LedgerState, tok Token) error {
	s.saves++
	takes, err := s.ledger(s.saves)
	s.clock.at = s.clock.at.Add(takes)
	if err != nil {
		return err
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

// saveAccrual conflicts for the store's first accrualLosses saves, and saves
// then.
func (a *contendedAccrual) saveAccrual(l AccrualLedger, tok Token) error {
	a.s.accrualSaves++
	if a.s.accrualSaves <= a.s.accrualLosses {
		return fmt.Errorf("save accrual ledger: %w", ErrBudgetStoreConflict)
	}
	return a.accrualStore.saveAccrual(l, tok)
}

// TestRecordCompletedUpload_SavesWithinItsDeadlines pins the #3096 review,
// rounds 1 and 2. A record saves its records and then their entries, each
// for up to 30 s, and tried the two once more when the first failed, so a
// store that kept changing held it for up to 2 minutes, saying nothing
// (round 1). With one 30 s for all its saves, records saved in 28.5 s left
// their entries only their 8 attempts, and a failure other than a conflict
// was no longer retried once 30 s had passed (round 2). The records' save
// keeps trying for 20 s, a failure other than a conflict is tried once
// more however long it took, their entries' save gets 10 s of its own, and
// it says once that the store is busy.
func TestRecordCompletedUpload_SavesWithinItsDeadlines(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name                string
		step                time.Duration
		ledger              func(int) (time.Duration, error)
		accrualLosses       int
		saves, accrualSaves int
		took                time.Duration
		busy                int
		err                 string
	}{
		{name: "its records' save keeps losing, and isn't retried", step: time.Second, ledger: losing(1<<30, 0),
			saves: 21, took: 20 * time.Second, busy: 1, err: "kept changing across 21 save attempts in 20s"},
		// The records take the first 10 s, and their entries 10 s of their own.
		{name: "its entries' save keeps losing", step: time.Second, ledger: losing(10, 0), accrualLosses: 1 << 30,
			saves: 11, accrualSaves: 11, took: 20 * time.Second, busy: 1},
		// Three slow attempts lose, the fourth is written at 28.5 s, and the
		// entries lose 10 times, at 500 ms each.
		{name: "its records take 28.5 s, and then its entries 5 s", step: mergeSaveMaxWait, ledger: losing(3, 9*time.Second),
			accrualLosses: 10, saves: 4, accrualSaves: 11, took: 33500 * time.Millisecond, busy: 1},
		{name: "its records' save fails with a 503 after 30 s, and is retried", step: time.Second,
			ledger: func(save int) (time.Duration, error) {
				if save == 1 {
					return 30 * time.Second, errSlowDown
				}
				return 0, nil
			},
			saves: 2, accrualSaves: 1, took: 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, accrualPath := localTestStore(t)
			c := newTestSaveClock(tc.step)
			store := &contendedRecordStore{localStore: base, clock: c, ledger: tc.ledger, accrualLosses: tc.accrualLosses}
			var log bytes.Buffer
			m := testManager(t, store, &log)
			start := c.now()
			m.saveWait, m.saveClock = c.wait, c.now
			err := m.RecordCompletedUploadPriced(ctx, ctx, "up-1", []ClassUsage{{StorageClass: config.StorageClassStandard,
				SizeBytes: 10 * gib, Objects: 1, Location: "s3://b/p"}}, "us-east-1", "up-1", "p", nil)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
			} else {
				require.NoError(t, err, "an entries' save that fails is warned of")
			}
			assert.Equal(t, tc.took, c.now().Sub(start))
			assert.Equal(t, tc.saves, store.saves)
			assert.Equal(t, tc.accrualSaves, store.accrualSaves)
			if tc.accrualSaves > tc.accrualLosses {
				assert.NotEmpty(t, readAccrualDoc(t, accrualPath).Entries, "the entries were saved")
			}
			assert.Equal(t, tc.busy, strings.Count(log.String(), "budget store is busy"), "it said so once, if at all")
		})
	}
}

// refusedPuts is an S3 client whose every put fails with errSlowDown, and
// ends the store's context first, as a signal or a caller that gives up
// does while S3 fails the save.
type refusedPuts struct {
	*fakeS3
	cancel context.CancelFunc
	puts   *int
}

// PutObject ends the context, and fails.
func (f refusedPuts) PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	f.cancel()
	*f.puts++
	return nil, errSlowDown
}

// TestRecordCompletedUpload_AStoreWhoseContextEndedIsNotRetried pins the
// #3096 review, round 2: the record's one retry of a failed save is made
// only while the store's context hasn't ended.
func TestRecordCompletedUpload_AStoreWhoseContextEndedIsNotRetried(t *testing.T) {
	isolateBudgetStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var puts int
	m := testManager(t, newS3Store(ctx, refusedPuts{fakeS3: newFakeS3(), cancel: cancel, puts: &puts}, "test-bucket",
		".cargoship/", nil), nil)
	err := m.RecordCompletedUploadPriced(context.Background(), context.Background(), "up-1", []ClassUsage{{
		StorageClass: config.StorageClassStandard, SizeBytes: 10 * gib, Objects: 1, Location: "s3://b/p"}},
		"us-east-1", "up-1", "p", nil)
	require.ErrorContains(t, err, "the upload's cost was not saved")
	assert.Equal(t, 1, puts, "no retry once the store's context ended")
}

// TestUpdateGlobalBudget_ItsWindowGetsTimeOfItsOwn pins the #3096 review,
// round 2: a global budget's limits saved in 28.5 s left the window's save,
// which shared the 30 s, only its 8 attempts, so the limits were saved and
// the window not. The window's save gets 10 s of its own.
func TestUpdateGlobalBudget_ItsWindowGetsTimeOfItsOwn(t *testing.T) {
	base, _ := localTestStore(t)
	c := newTestSaveClock(mergeSaveMaxWait)
	store := &contendedRecordStore{localStore: base, clock: c, ledger: losing(3, 9*time.Second), accrualLosses: 10}
	m := testManager(t, store, nil)
	m.saveWait, m.saveClock = c.wait, c.now
	b := m.accrualBook()
	b.wait, b.saveNow = c.wait, c.now
	limit := 100.0
	_, err := m.UpdateGlobalBudget(BudgetLimitsUpdate{MaxBudget: &limit, Window: &WindowSpec{Type: WindowMonthly}})
	require.NoError(t, err, "the limits and the window are both saved")
	assert.Equal(t, 4, store.saves)
	assert.Equal(t, 11, store.accrualSaves)
}
