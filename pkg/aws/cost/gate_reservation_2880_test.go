package cost

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #2880: two uploads that gated against one budget at once both passed, and
// together took it over: each process checked the budget against its own
// read of the store, and recorded its spend only after its run. A gate now
// reserves what it projects, through a compare-and-swap of the store's
// reservations, and every later gate counts the live reservations of the
// others; the run's record replaces it, and an expiry clears a dead run's.

// reservedLifetimeBudget is a store with project p's budget of usd, in a
// lifetime window.
func reservedLifetimeBudget(t *testing.T, usd float64) localStore {
	t.Helper()
	store, _ := localTestStore(t)
	set := testManager(t, store, &bytes.Buffer{})
	require.NoError(t, set.SetProjectBudget("p", usd, 0, 0.8, 0.8))
	_, err := set.UpdateProjectBudget("p", BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowLifetime}})
	require.NoError(t, err)
	return store
}

// bigLoad is 300 GiB of STANDARD in one object: about $5.56 net projected
// in a lifetime window, a month of it and its PUT. Two are over $10.
var bigLoad = []NewUpload{gatedUpload(config.StorageClassStandard, 300*gib, 1)}

// reservationsIn is the reservations store holds, by id.
func reservationsIn(t *testing.T, store localStore) []string {
	t.Helper()
	r, err := store.reservationStore().loadReservations(context.Background())
	require.NoError(t, err)
	var ids []string
	for _, res := range r.doc.Reservations {
		ids = append(ids, res.ID)
	}
	return ids
}

// abandon stops h's renewals without releasing it: a run that died.
func (h *BudgetHold) abandon() {
	h.g.mu.Lock()
	h.ended = true
	h.g.mu.Unlock()
	h.g.stopRenewing()
}

// renew renews h's reservation, with its gate's others, now.
func (h *BudgetHold) renew() error { return h.g.renew() }

// renewingEvery starts h's renewals again, every d.
func (h *BudgetHold) renewingEvery(d time.Duration) {
	close(h.g.stop)
	<-h.g.done
	h.g.renewEvery = d
	h.g.start()
}

// storing names h for uploadID and marks it storing: its run stored data.
func storing(t *testing.T, h *BudgetHold, uploadID string) {
	t.Helper()
	require.NoError(t, h.Name(uploadID))
	require.NoError(t, h.Stored())
}

// pinnedClock is a clock tests move by hand, shared by the managers of one
// store, as one host's wall clock is.
type pinnedClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *pinnedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *pinnedClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// clockedManagers are n managers on store, each on clock.
func clockedManagers(t *testing.T, store BudgetStore, clock *pinnedClock, n int) []*Manager {
	t.Helper()
	var ms []*Manager
	for range n {
		m := testManager(t, store, &bytes.Buffer{})
		m.SetAccrualClock(clock.now)
		ms = append(ms, m)
	}
	return ms
}

// TestReserveWindowBudgets_TheSecondConcurrentGateRefuses is the issue's
// repro: two managers on one store with a $10 lifetime budget, each loaded
// before either gates, each gating 300 GiB of STANDARD. The first gate
// passes and reserves; the second counts that reservation and refuses,
// naming it. Once the first releases, the second passes.
func TestReserveWindowBudgets_TheSecondConcurrentGateRefuses(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	a := testManager(t, store, &bytes.Buffer{})
	b := testManager(t, store, &bytes.Buffer{})

	ha, err := a.ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err, "the first gate passes")
	hb, err := b.ReserveWindowBudgets("p", "", bigLoad)
	var over *BudgetExceededError
	require.True(t, errors.As(err, &over), "the second gate refuses: %v", err)
	assert.Nil(t, hb)
	assert.Greater(t, over.ProjectedSpend, 10.0)
	assert.Equal(t, 1, over.Projection.ReservedUploads)
	assert.InDelta(t, over.ProjectedSpend, over.CurrentSpend+over.AdditionalCost, 1e-9, "the spend before this upload counts the reservation")
	assert.Contains(t, err.Error(), "1 upload in flight that another gate let through, reserved until its record counts it")
	assert.NotContains(t, err.Error(), "every upload is refused", "the data and the reservation alone are under the budget")

	require.NoError(t, ha.Release())
	assert.Empty(t, reservationsIn(t, store), "a release removes it")
	hb, err = b.ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err, "once the first is released, the second passes")
	require.NoError(t, hb.Release())
	require.NoError(t, hb.Release(), "a second release does nothing")
	require.NoError(t, (*BudgetHold)(nil).Release(), "nor does a nil hold's")
}

// TestReserveWindowBudgets_TheUploadsInFlightAloneOverTheBudget: a budget
// lowered under what the uploads in flight reserved refuses every upload,
// and says it is until one of them ends, not for good.
func TestReserveWindowBudgets_TheUploadsInFlightAloneOverTheBudget(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	a, b := testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})
	ha, err := a.ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	defer func() { require.NoError(t, ha.Release()) }()
	_, err = a.UpdateProjectBudget("p", BudgetLimitsUpdate{MaxBudget: ptr(5)})
	require.NoError(t, err)

	_, err = b.ReserveWindowBudgets("p", "", []NewUpload{gatedUpload(config.StorageClassStandard, gib, 1)})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "existing data and the uploads in flight reach 5.56 USD net (6.95 list), so every upload is refused until one of them ends")
}

// raceStore is a local store whose reservations, at its first save, let
// before run first: another gate that read and wrote in between this one's
// read and its write.
type raceStore struct {
	localStore
	before func()
	once   *sync.Once
}

func (s raceStore) reservationStore() reservationStore {
	return racedReservations{reservationStore: s.localStore.reservationStore(), before: s.before, once: s.once}
}

type racedReservations struct {
	reservationStore
	before func()
	once   *sync.Once
}

func (r racedReservations) saveReservations(ctx context.Context, d reservationDoc, tok Token) error {
	r.once.Do(r.before)
	return r.reservationStore.saveReservations(ctx, d, tok)
}

// TestReserveWindowBudgets_TheGateThatLosesTheSwapCountsTheWinner: b reads
// the reservations and checks before a writes, so b's check passes on what
// it read; its write, after a's, fails the compare-and-swap, and b reads
// again, counts a's reservation, and refuses.
func TestReserveWindowBudgets_TheGateThatLosesTheSwapCountsTheWinner(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	a := testManager(t, store, &bytes.Buffer{})
	var ha *BudgetHold
	var aErr error
	raced := raceStore{localStore: store, once: &sync.Once{}, before: func() { ha, aErr = a.ReserveWindowBudgets("p", "", bigLoad) }}
	b := testManager(t, raced, &bytes.Buffer{})

	hb, err := b.ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, aErr, "a's gate, between b's read and b's write, passes")
	defer func() { require.NoError(t, ha.Release()) }()
	var over *BudgetExceededError
	require.True(t, errors.As(err, &over), "b's gate refuses on its second read: %v", err)
	assert.Nil(t, hb)
	assert.Equal(t, []string{ha.res.ID}, reservationsIn(t, store), "only a's is written")
}

// TestReserveWindowBudgets_ADeadRunsReservationExpires: a reservation no
// one renews lapses ReservationTTL after it was made, and a later gate
// neither counts it nor keeps it.
func TestReserveWindowBudgets_ADeadRunsReservationExpires(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC()}
	ms := clockedManagers(t, store, clock, 2)

	ha, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	ha.abandon()

	clock.add(ReservationTTL - time.Second)
	_, err = ms[1].ReserveWindowBudgets("p", "", bigLoad)
	require.Error(t, err, "live until its expiry")

	clock.add(2 * time.Second)
	hb, err := ms[1].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err, "expired, it isn't counted")
	assert.Equal(t, []string{hb.res.ID}, reservationsIn(t, store), "nor kept")
	require.NoError(t, hb.Release())
}

// TestBudgetHold_ARenewalKeepsALongUploadsReservation: a hold renews its
// reservation, so it stays counted past ReservationTTL from the gate; and
// one another gate dropped as expired, a renewal that came late, is put
// back, since the upload is still running.
func TestBudgetHold_ARenewalKeepsALongUploadsReservation(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC()}
	ms := clockedManagers(t, store, clock, 3)

	ha, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	defer func() { require.NoError(t, ha.Release()) }()
	clock.add(ReservationTTL - time.Minute)
	require.NoError(t, ha.renew())
	clock.add(2 * time.Minute)
	_, err = ms[1].ReserveWindowBudgets("p", "", bigLoad)
	require.Error(t, err, "renewed, it is counted past its first expiry")

	clock.add(ReservationTTL)
	small := []NewUpload{gatedUpload(config.StorageClassStandard, gib, 1)}
	hc, err := ms[2].ReserveWindowBudgets("p", "", small)
	require.NoError(t, err)
	defer func() { require.NoError(t, hc.Release()) }()
	assert.Equal(t, []string{hc.res.ID}, reservationsIn(t, store), "a's lapsed, and c's gate dropped it")
	require.NoError(t, ha.renew())
	assert.ElementsMatch(t, []string{ha.res.ID, hc.res.ID}, reservationsIn(t, store), "a's renewal puts it back")
	_, err = ms[1].ReserveWindowBudgets("p", "", bigLoad)
	require.Error(t, err, "and it is counted again")
}

// TestBudgetHold_RenewsOnItsOwn: a hold renews its reservation while the
// upload runs, with no call from its caller, and stops once released.
func TestBudgetHold_RenewsOnItsOwn(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	clock := &pinnedClock{at: time.Now().UTC()}
	h, err := clockedManagers(t, store, clock, 1)[0].ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	// Its first renewal is minutes away: start its renewals again, sooner.
	first := h.Expires()
	clock.add(time.Minute)
	h.renewingEvery(5 * time.Millisecond)
	require.Eventually(t, func() bool { return h.Expires().Equal(first.Add(time.Minute)) }, 10*time.Second, 5*time.Millisecond,
		"a renewal moves the expiry on")
	require.NoError(t, h.Release())
	assert.Empty(t, reservationsIn(t, store))
	select {
	case <-h.g.done:
	default:
		t.Fatal("a released hold's renewals have stopped")
	}
}

// TestReserveWindowBudgets_ARetryOrAResumeDoesntCountItself: a gate
// replaces an earlier reservation of its own Manager's (a ghostship cycle
// after one whose release failed), and one made for the upload it resumes
// (a run that died) once it lapses, instead of counting it with its own.
// Until then it counts it (#2880 review, round 6): the run it was made for
// may be running still, on another host.
func TestReserveWindowBudgets_ARetryOrAResumeDoesntCountItself(t *testing.T) {
	t.Run("the same manager", func(t *testing.T) {
		store := reservedLifetimeBudget(t, 10)
		a := testManager(t, store, &bytes.Buffer{})
		first, err := a.ReserveWindowBudgets("p", "", bigLoad)
		require.NoError(t, err)
		first.abandon() // its release failed
		again, err := a.ReserveWindowBudgets("p", "", bigLoad)
		require.NoError(t, err, "its own isn't counted")
		assert.Equal(t, []string{again.res.ID}, reservationsIn(t, store), "it is replaced")
		require.NoError(t, again.Release())
	})
	t.Run("a resume of the upload", func(t *testing.T) {
		store := reservedLifetimeBudget(t, 10)
		clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
		ms := clockedManagers(t, store, clock, 3)
		dead, err := ms[0].ReserveWindowBudgets("p", "", bigLoad)
		require.NoError(t, err)
		require.NoError(t, dead.Name("up-1"), "the pipeline made its id")
		dead.abandon() // the run died

		_, err = ms[1].ReserveWindowBudgets("p", "up-2", bigLoad)
		require.Error(t, err, "another upload counts it")
		_, err = ms[2].ReserveWindowBudgets("p", "up-1", bigLoad)
		require.Error(t, err, "its resume counts it while it may be running still")
		clock.add(ReservationTTL + time.Second)
		resumed, err := ms[2].ReserveWindowBudgets("p", "up-1", bigLoad)
		require.NoError(t, err, "once it lapses, its resume replaces it")
		assert.Equal(t, []string{resumed.res.ID}, reservationsIn(t, store))
		require.NoError(t, resumed.Release())
	})
}

// TestReserveWindowBudgets_EachBudgetCountsTheReservationsInIt: a project's
// budget counts its own project's reservations, and the global budget
// every project's.
func TestReserveWindowBudgets_EachBudgetCountsTheReservationsInIt(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	set := testManager(t, store, &bytes.Buffer{})
	require.NoError(t, set.SetProjectBudget("q", 10, 0, 0.8, 0.8))
	_, err := set.UpdateProjectBudget("q", BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowLifetime}})
	require.NoError(t, err)
	a, b := testManager(t, store, &bytes.Buffer{}), testManager(t, store, &bytes.Buffer{})

	hq, err := a.ReserveWindowBudgets("q", "", bigLoad)
	require.NoError(t, err)
	hp, err := b.ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err, "q's reservation isn't in p's budget")
	require.NoError(t, hp.Release())

	require.NoError(t, set.SetGlobalBudget(10, 0, 0.8, 0.8))
	_, err = set.UpdateGlobalBudget(BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowLifetime}})
	require.NoError(t, err)
	_, err = b.ReserveWindowBudgets("p", "", bigLoad)
	var over *BudgetExceededError
	require.True(t, errors.As(err, &over), "the global budget counts q's: %v", err)
	assert.Equal(t, "global", over.BudgetType)
	require.NoError(t, hq.Release())
}

// TestReserveWindowBudgets_NothingToReserve: with no cost budget or volume
// quota, the gate checks and reserves nothing. With only a volume quota it
// reserved nothing either before #2947; it now reserves the upload's
// volume, which the quota counts.
func TestReserveWindowBudgets_NothingToReserve(t *testing.T) {
	store, _ := localTestStore(t)
	m := testManager(t, store, &bytes.Buffer{})
	h, err := m.ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	assert.Nil(t, h)
	path, err := store.file()
	require.NoError(t, err)
	assert.NoFileExists(t, reservationSibling(path), "nothing is written")
	// #2947: a volume quota alone reserves, as a cost budget does.
	require.NoError(t, m.SetProjectBudget("p", 0, 500, 0.8, 0.8))
	h, err = m.ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	require.NotNil(t, h, "a volume quota alone reserves the upload's volume")
	require.NoError(t, h.Release())
}

// TestReservations_AnOlderCargoshipNeitherDropsNorChokesOnThem: the
// reservations are a document no release before v0.56.0 reads or writes.
// A gate's reservation leaves the budget store and its accrual ledger as
// they were; a ledger save, as every release makes one, leaves the
// reservations as they were; and the ledger reads with them beside it.
func TestReservations_AnOlderCargoshipNeitherDropsNorChokesOnThem(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	path, err := store.file()
	require.NoError(t, err)
	before := map[string][]byte{}
	for _, f := range []string{path, accrualSibling(path)} {
		before[f], _ = os.ReadFile(f) //nolint:gosec // a test's temp file
	}

	a := testManager(t, store, &bytes.Buffer{})
	ha, err := a.ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	defer func() { require.NoError(t, ha.Release()) }()
	for f, data := range before {
		now, _ := os.ReadFile(f) //nolint:gosec // a test's temp file
		assert.Equal(t, data, now, "%s is as it was", filepath.Base(f))
	}
	reservations, err := os.ReadFile(reservationSibling(path))
	require.NoError(t, err)

	// A ledger save, of a record, and a read of the ledger.
	require.NoError(t, a.RecordCompletedUploadByClass(context.Background(), "up-a",
		[]ClassUsage{{StorageClass: config.StorageClassStandard, SizeBytes: gib, Objects: 1}}, "us-east-1", "up-a", "p", nil))
	after, err := os.ReadFile(reservationSibling(path))
	require.NoError(t, err)
	assert.Equal(t, reservations, after, "a ledger save leaves the reservations")
	_, _, _, err = readAccrualFile(accrualSibling(path))
	require.NoError(t, err, "the ledger reads with the reservations beside it")
}

// TestReserveWindowBudgets_FailsClosedOnReservationsItCantRead: a gate
// whose reservations don't parse, or are a newer format's, can't tell what
// other gates hold, so it refuses, as one whose ledger can't be used does,
// and writes nothing over them.
func TestReserveWindowBudgets_FailsClosedOnReservationsItCantRead(t *testing.T) {
	for name, tc := range map[string]struct{ doc, want string }{
		"unparseable":    {"{not json", "it can be deleted"},
		"no format":      {`{"reservations": []}`, `it has no "format"`},
		"a newer format": {`{"format": 2}`, "upgrade cargoship to read them"},
		"an expiry before it": {`{"format": 1, "reservations": [{"id": "r", "holder": "h", "loads": [], "made": "2999-01-02T00:00:00Z", "expires": "2999-01-01T00:00:00Z"}]}`,
			"reservation r can't be counted: it expires at 2999-01-01T00:00:00Z, not after it was made"},
	} {
		t.Run(name, func(t *testing.T) {
			store := reservedLifetimeBudget(t, 10)
			path, err := store.file()
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(reservationSibling(path), []byte(tc.doc), 0o600))
			m := testManager(t, store, &bytes.Buffer{})
			h, err := m.ReserveWindowBudgets("p", "", bigLoad)
			assert.Nil(t, h)
			var ue *BudgetUnenforceableError
			require.True(t, errors.As(err, &ue), "%v", err)
			assert.Contains(t, err.Error(), tc.want)
			data, rerr := os.ReadFile(reservationSibling(path))
			require.NoError(t, rerr)
			assert.Equal(t, tc.doc, string(data), "nothing is written over it")
		})
	}
}

// TestReserveWindowBudgets_AnS3Store: on an S3 store the reservations are
// accrual/v1/reservations.json, beside the ledger, written with a
// conditional PUT; the second gate counts the first's, and a release
// leaves none.
func TestReserveWindowBudgets_AnS3Store(t *testing.T) {
	isolateBudgetStore(t)
	f := newFakeS3()
	set := testManager(t, newTestS3Store(f), nil)
	require.NoError(t, set.SetProjectBudget("p", 10, 0, 0.8, 0.8))
	_, err := set.UpdateProjectBudget("p", BudgetLimitsUpdate{Window: &WindowSpec{Type: WindowLifetime}})
	require.NoError(t, err)
	a, b := testManager(t, newTestS3Store(f), nil), testManager(t, newTestS3Store(f), nil)

	ha, err := a.ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	const key = ".cargoship/accrual/v1/reservations.json"
	f.mu.Lock()
	_, ok := f.objects[key]
	f.mu.Unlock()
	require.True(t, ok, "written beside the ledger")
	_, err = b.ReserveWindowBudgets("p", "", bigLoad)
	var over *BudgetExceededError
	require.True(t, errors.As(err, &over), "%v", err)

	require.NoError(t, ha.Release())
	r, err := newTestS3Store(f).reservationStore().loadReservations(context.Background())
	require.NoError(t, err)
	assert.Empty(t, r.doc.Reservations)
	hb, err := b.ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err)
	require.NoError(t, hb.Release())
}

// allDownS3 is an S3 that fails every list and read with *err while it is
// set: a store S3 can't be reached for.
type allDownS3 struct {
	budgetsDownS3
}

func (b allDownS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if *b.err != nil {
		return nil, *b.err
	}
	return b.s3API.GetObject(ctx, in, opts...)
}

// TestReserveWindowBudgets_BudgetsFromTheMirror: with S3 unreadable, so the
// budgets are read from the local mirror, the gate refuses as
// CheckWindowBudgets does, naming the mirror and what S3 said, not the
// reservations it couldn't read either.
func TestReserveWindowBudgets_BudgetsFromTheMirror(t *testing.T) {
	ctx := context.Background()
	isolateBudgetStore(t)
	var down error
	client := allDownS3{budgetsDownS3{s3API: newFakeS3(), err: &down}}
	mirror := localStore{path: filepath.Join(t.TempDir(), "budgets.json")}
	m := testManager(t, newS3Store(ctx, client, "test-bucket", ".cargoship/", &mirror), &bytes.Buffer{})
	require.NoError(t, m.SetProjectBudget("p", 1000, 0, 0.8, 0.8))
	h, err := m.ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err, "S3 can be read")
	require.NoError(t, h.Release())

	down = accessDenied()
	require.NoError(t, m.Reload(), "the mirror is served")
	h, err = m.ReserveWindowBudgets("p", "", bigLoad)
	assert.Nil(t, h)
	var ue *BudgetUnenforceableError
	require.ErrorAs(t, err, &ue)
	assert.ErrorIs(t, err, errBudgetsFromMirror)
	assert.NotContains(t, err.Error(), "reservations")
}
