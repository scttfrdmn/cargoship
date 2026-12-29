package cost

import (
	"bytes"
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// #2947: a volume quota was checked on the records alone, before the gate
// reserved anything, and a gate with no cost budget reserved nothing, so
// two uploads that gated at once on two machines each passed a quota their
// sum went over. The gate now reserves for a volume quota too, and checks
// each volume quota with the reservations it judged counted, at every
// attempt of its compare-and-swap, in each quota's scope.

// volumeQuota is a local store whose project p has a volume quota of
// quotaGB and no cost budget, with recordedGB GiB of p's recorded.
func volumeQuota(t *testing.T, quotaGB float64, recordedGB int64) localStore {
	t.Helper()
	store, _ := localTestStore(t)
	m := testManager(t, store, &bytes.Buffer{})
	require.NoError(t, m.SetProjectBudget("p", 0, quotaGB, 0.8, 0.8))
	if recordedGB > 0 {
		recordVolume(t, m, "p", recordedGB)
	}
	return store
}

// recordVolume records gb GiB of STANDARD for project through m.
func recordVolume(t *testing.T, m *Manager, project string, gb int64) {
	t.Helper()
	usage := []ClassUsage{{StorageClass: config.StorageClassStandard, SizeBytes: gb * gib, StoredBytes: gb * gib, Objects: 1}}
	require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "recorded", usage, "us-east-1", "rec-"+newReservationID(),
		project, nil))
}

// volumeLoad is gb GiB of STANDARD in one object.
func volumeLoad(gb int64) []NewUpload {
	return []NewUpload{gatedUpload(config.StorageClassStandard, gb*gib, 1)}
}

// gateVolume is a gate on store, of a fresh manager on clock, for gb GiB
// of project's.
func gateVolume(t *testing.T, store BudgetStore, clock *pinnedClock, project string, gb int64) (*BudgetHold, error) {
	t.Helper()
	return clockedManager(t, store, clock).ReserveWindowBudgets(project, "", volumeLoad(gb))
}

// overVolume asserts err is a volume quota's refusal.
func overVolume(t *testing.T, err error) {
	t.Helper()
	var over *VolumeQuotaExceededError
	require.True(t, errors.As(err, &over), "a volume quota's refusal: %v", err)
}

// TestReserveUploads_AVolumeQuotaCountsTheUploadsInFlight is #2947's repro:
// a 100 GB quota with 10 GB recorded, and two 60 GB uploads gated on two
// machines before either records. The first reserves its 60 GB, so the
// second is refused; once the first is released, the second fits.
func TestReserveUploads_AVolumeQuotaCountsTheUploadsInFlight(t *testing.T) {
	store := volumeQuota(t, 100, 10)
	clock := &pinnedClock{at: time.Now().UTC()}
	ha, err := gateVolume(t, store, clock, "p", 60)
	require.NoError(t, err, "10 GB recorded and 60 in: under the 100 GB quota")
	require.NotNil(t, ha, "a volume quota alone reserves what its gate lets through")

	_, err = gateVolume(t, store, clock, "p", 60)
	overVolume(t, err)
	assert.Contains(t, err.Error(), "project volume quota exceeded: project=p, max_volume=100.00 GB, current_volume=10.00 GB, "+
		"reserved_volume=60.00 GB, additional_volume=60.00 GB, projected_volume=130.00 GB, overage=30.00 GB")
	assert.Contains(t, err.Error(), "1 upload in flight that another gate let through, reserved until its record counts it")
	assert.NotContains(t, err.Error(), "every upload is refused", "the records and the reservation alone are under the quota")

	require.NoError(t, ha.Release())
	hb, err := gateVolume(t, store, clock, "p", 60)
	require.NoError(t, err, "once the first is released, the second fits")
	require.NoError(t, hb.Release())
}

// The second gate's check passes on what it read; a's write lands before
// b's, so b's compare-and-swap fails, and b's next read counts a's
// reservation against the quota, as it does a cost budget. Beside a cost
// budget, which reserved before #2947, the volume quota was checked before
// the gate's loop, on the records alone, so b passed it.
func TestReserveUploads_TheVolumeGateThatLosesTheSwapCountsTheWinner(t *testing.T) {
	for _, tc := range []struct {
		name string
		usd  float64
	}{
		{"a volume quota alone", 0},
		{"beside a cost budget", 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := volumeQuota(t, 100, 10)
			if tc.usd > 0 {
				_, err := testManager(t, store, &bytes.Buffer{}).UpdateProjectBudget("p",
					BudgetLimitsUpdate{MaxBudget: ptr(tc.usd), Window: &WindowSpec{Type: WindowLifetime}})
				require.NoError(t, err)
			}
			a := testManager(t, store, &bytes.Buffer{})
			var ha *BudgetHold
			var aErr error
			raced := raceStore{localStore: store, once: &sync.Once{}, before: func() { ha, aErr = a.ReserveWindowBudgets("p", "", volumeLoad(60)) }}
			_, err := testManager(t, raced, &bytes.Buffer{}).ReserveWindowBudgets("p", "", volumeLoad(60))
			require.NoError(t, aErr, "a's gate, between b's read and b's write, passes")
			require.NotNil(t, ha)
			defer func() { require.NoError(t, ha.Release()) }()
			overVolume(t, err)
			assert.Contains(t, err.Error(), "reserved_volume=60.00 GB")
		})
	}
}

func TestReserveUploads_EachVolumeQuotaCountsTheReservationsInItsScope(t *testing.T) {
	clock := &pinnedClock{at: time.Now().UTC()}
	t.Run("a project's quota counts its project's", func(t *testing.T) {
		store := volumeQuota(t, 100, 10)
		require.NoError(t, testManager(t, store, &bytes.Buffer{}).SetProjectBudget("q", 0, 1000, 0.8, 0.8))
		hq, err := gateVolume(t, store, clock, "q", 60)
		require.NoError(t, err)
		require.NotNil(t, hq)
		defer func() { require.NoError(t, hq.Release()) }()
		hp, err := gateVolume(t, store, clock, "p", 60)
		require.NoError(t, err, "q's upload isn't p's")
		require.NoError(t, hp.Release())
	})
	t.Run("the global ceiling counts every project's", func(t *testing.T) {
		store, _ := localTestStore(t)
		set := testManager(t, store, &bytes.Buffer{})
		require.NoError(t, set.SetGlobalBudget(0, 100, 0.8, 0.8))
		recordVolume(t, set, "p", 10)
		hq, err := gateVolume(t, store, clock, "q", 60)
		require.NoError(t, err)
		require.NotNil(t, hq)
		defer func() { require.NoError(t, hq.Release()) }()
		_, err = gateVolume(t, store, clock, "p", 60)
		overVolume(t, err)
		assert.Contains(t, err.Error(), "global volume quota exceeded: max_volume=100.00 GB, current_volume=10.00 GB, reserved_volume=60.00 GB")
	})
	t.Run("a budget period's quota counts every project's", func(t *testing.T) {
		store, _ := localTestStore(t)
		cfg := testCostConfig()
		cfg.BudgetPeriods = []config.BudgetPeriod{{Type: config.BudgetPeriodMonthly, MaxVolumeGB: 100}}
		gate := func(project string) (*BudgetHold, error) {
			m, err := newManagerWithStore(cfg, aws.Config{}, nil, store)
			require.NoError(t, err)
			m.saveWait = noWait
			return m.ReserveWindowBudgets(project, "", volumeLoad(60))
		}
		hq, err := gate("q")
		require.NoError(t, err)
		require.NotNil(t, hq)
		defer func() { require.NoError(t, hq.Release()) }()
		_, err = gate("p")
		overVolume(t, err)
		assert.Contains(t, err.Error(), "global volume quota exceeded: max_volume=100.00 GB, current_volume=0.00 GB, reserved_volume=60.00 GB")
	})
}

// A volume quota counts a reservation as long as a cost budget does: a left
// one until it expires, one whose run stopped renewing it while it held
// stored data until it is no longer kept (Keep), and a dead run's that
// stored nothing until it expires.
func TestReserveUploads_AVolumeQuotaCountsAReservationAsLongAsACostBudgetDoes(t *testing.T) {
	t.Run("a left one", func(t *testing.T) {
		store := volumeQuota(t, 100, 10)
		clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
		h, err := gateVolume(t, store, clock, "p", 60)
		require.NoError(t, err)
		require.NotNil(t, h)
		storing(t, h, "up-1")
		left, err := h.End()
		require.NoError(t, err)
		require.True(t, left)

		_, err = gateVolume(t, store, clock, "p", 60)
		overVolume(t, err)
		assert.Contains(t, err.Error(), "upload up-1 was left at", "with the way on")
		assert.Contains(t, err.Error(), "cargoship resume up-1")

		clock.add(LeftReservationTTL + time.Minute)
		h2, err := gateVolume(t, store, clock, "p", 60)
		require.NoError(t, err, "a left one lapses at its expiry")
		defer func() { require.NoError(t, h2.Release()) }()
		require.NotEmpty(t, h2.Notes())
		assert.Contains(t, h2.Notes()[0], "so the budget gate no longer counts it", "not the cost budget: there is none")
	})
	t.Run("one whose run stopped renewing it, holding stored data", func(t *testing.T) {
		store := volumeQuota(t, 100, 10)
		clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
		h, err := gateVolume(t, store, clock, "p", 60)
		require.NoError(t, err)
		require.NotNil(t, h)
		storing(t, h, "up-1")
		h.abandon()
		clock.add(ReservationTTL + time.Minute)
		_, err = gateVolume(t, store, clock, "p", 60)
		overVolume(t, err)
		assert.Contains(t, err.Error(), "the run stopped renewing it")
		clock.add(LeftReservationTTL)
		h2, err := gateVolume(t, store, clock, "p", 60)
		require.NoError(t, err, "no longer kept")
		require.NoError(t, h2.Release())
	})
	t.Run("a dead run's that stored nothing", func(t *testing.T) {
		store := volumeQuota(t, 100, 10)
		clock := &pinnedClock{at: time.Now().UTC().Truncate(time.Second)}
		h, err := gateVolume(t, store, clock, "p", 60)
		require.NoError(t, err)
		require.NotNil(t, h)
		h.abandon()
		_, err = gateVolume(t, store, clock, "p", 60)
		overVolume(t, err)
		clock.add(ReservationTTL + time.Minute)
		h2, err := gateVolume(t, store, clock, "p", 60)
		require.NoError(t, err, "expired, it isn't counted")
		require.NoError(t, h2.Release())
	})
}

// An upload the gate couldn't price has no loads to reserve for a cost
// budget, as before, but its bytes are reserved for the volume quotas
// (VolumeBytes): a cost gate doesn't price them, at the table's highest or
// at all, and a volume quota counts them.
func TestReserveUploads_AnUnpricedUploadsBytesAreReservedForTheVolumeQuotasAlone(t *testing.T) {
	store := reservedLifetimeBudget(t, 10)
	set := testManager(t, store, &bytes.Buffer{})
	_, err := set.UpdateProjectBudget("p", BudgetLimitsUpdate{MaxVolumeGB: ptr(500)})
	require.NoError(t, err)
	ha, err := testManager(t, store, &bytes.Buffer{}).ReserveUploads("p", HoldRequest{VolumeBytes: 300 * gib})
	require.NoError(t, err)
	require.Len(t, ha, 1)
	defer func() { require.NoError(t, ha[0].Release()) }()
	rs := storedReservations(t, store)
	require.Len(t, rs, 1)
	assert.Empty(t, rs[0].Loads, "nothing priced, so nothing for a cost gate to price")
	assert.Equal(t, 300*gib, rs[0].VolumeBytes)

	_, err = testManager(t, store, &bytes.Buffer{}).ReserveWindowBudgets("p", "", bigLoad)
	overVolume(t, err)
	assert.Contains(t, err.Error(), "reserved_volume=300.00 GB, additional_volume=300.00 GB")

	_, err = set.UpdateProjectBudget("p", BudgetLimitsUpdate{MaxVolumeGB: ptr(1000)})
	require.NoError(t, err)
	hb, err := testManager(t, store, &bytes.Buffer{}).ReserveWindowBudgets("p", "", bigLoad)
	require.NoError(t, err, "the cost gate doesn't price the unpriced reservation: one $5.56 load is under $10")
	require.NoError(t, hb.Release())
}

// A reservation's volume is its VolumeBytes; one with none, as a gate
// before #2947 wrote, is counted at the bytes its loads were priced on,
// each load at its largest class's, which errs high.
func TestReserveUploads_AReservationWithNoVolumeIsCountedAtItsLoadsBytes(t *testing.T) {
	store := volumeQuota(t, 100, 0)
	clock := &pinnedClock{at: time.Now().UTC()}
	loads := [][]NewUpload{{gatedUpload(config.StorageClassStandard, 50*gib, 1), gatedUpload(config.StorageClassGlacier, 55*gib, 1)}}
	ha, err := clockedManager(t, store, clock).ReserveUploads("p", HoldRequest{Loads: loads, VolumeBytes: 45 * gib})
	require.NoError(t, err)
	require.Len(t, ha, 1)
	defer func() { require.NoError(t, ha[0].Release()) }()

	_, err = gateVolume(t, store, clock, "p", 60)
	overVolume(t, err)
	assert.Contains(t, err.Error(), "reserved_volume=45.00 GB", "its upload's size, as its gate gave it")

	editReservations(t, store, func(e map[string]any) { delete(e, "volume_bytes") })
	_, err = gateVolume(t, store, clock, "p", 50)
	overVolume(t, err)
	assert.Contains(t, err.Error(), "reserved_volume=55.00 GB", "its largest class's priced bytes")

	editReservations(t, store, func(e map[string]any) { firstLoad(e)["class"] = "A_LATER_CLASS" })
	hb, err := gateVolume(t, store, clock, "p", 10)
	require.NoError(t, err)
	require.NotNil(t, hb)
	defer func() { require.NoError(t, hb.Release()) }()
	for _, n := range hb.Notes() {
		assert.NotContains(t, n, "counted high", "no cost budget counts it, so nothing is counted high")
	}
}

// A reservation whose volume can't be counted, a negative one, refuses as a
// load that can't be counted does, naming the command that removes it; so
// do reservations a volume quota's gate can't read, which it refused
// nothing for before.
func TestReserveUploads_AVolumeQuotaRefusesOnReservationsItCantCount(t *testing.T) {
	t.Run("a negative volume", func(t *testing.T) {
		store := volumeQuota(t, 100, 0)
		clock := &pinnedClock{at: time.Now().UTC()}
		h, err := gateVolume(t, store, clock, "p", 10)
		require.NoError(t, err)
		require.NotNil(t, h)
		h.abandon()
		editReservations(t, store, func(e map[string]any) { e["volume_bytes"] = -1 })
		_, err = gateVolume(t, store, clock, "p", 10)
		var un *BudgetUnenforceableError
		require.True(t, errors.As(err, &un), "%v", err)
		assert.True(t, un.VolumeQuota, "no cost budget applies")
		assert.Contains(t, err.Error(), "the volume quota can't be enforced")
		assert.Contains(t, err.Error(), "a negative volume")
		assert.Contains(t, err.Error(), ReleaseCommand(h.ID()))
	})
	t.Run("a document it can't read", func(t *testing.T) {
		store := volumeQuota(t, 100, 0)
		path, err := store.file()
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(reservationSibling(path), []byte("{not json"), 0o600))
		_, err = gateVolume(t, store, &pinnedClock{at: time.Now().UTC()}, "p", 10)
		var un *BudgetUnenforceableError
		require.True(t, errors.As(err, &un), "%v", err)
		assert.True(t, un.VolumeQuota, "no cost budget applies")
		assert.Contains(t, err.Error(), "the volume quota can't be enforced")
	})
}

// A gate refused on a volume quota after a write of its that may have
// landed, its answer lost and its retry answered 412, ends what that write
// left, as a cost refusal does.
func TestReserveUploads_AVolumeRefusalAfterAWriteThatMayHaveLandedEndsIt(t *testing.T) {
	base := volumeQuota(t, 100, 10)
	var other string
	s := &script{steps: []scriptStep{{landed: true, then: func() { other = putHeld(t, base, "p", 40) }}}}
	_, err := testManager(t, scriptedStore{localStore: base, s: s}, &bytes.Buffer{}).ReserveWindowBudgets("p", "", volumeLoad(60))
	overVolume(t, err)
	require.NotEmpty(t, other)
	assert.Equal(t, []string{other}, reservationsIn(t, base), "its landed write is ended: its run stored nothing")
}

// putHeld writes in store, as another gate's write would, a reservation of
// project's that a run holds, of gb GiB, and returns its id.
func putHeld(t *testing.T, store localStore, project string, gb int64) string {
	t.Helper()
	rs := store.reservationStore()
	r, err := rs.loadReservations(context.Background())
	require.NoError(t, err)
	now := time.Now().UTC()
	res := budgetReservation{ID: newReservationID(), Holder: newReservationID(), Project: project,
		Loads: [][]reservedUpload{{reservedOf(volumeLoad(gb)[0])}}, Made: now, Expires: now.Add(ReservationTTL)}
	require.NoError(t, rs.saveReservations(context.Background(), reservationDoc{Reservations: append(r.doc.Reservations, res)}, r.token))
	return res.ID
}

// When the records and the uploads in flight alone are over the quota,
// the refusal says every upload is refused until one of them ends.
func TestReserveUploads_TheVolumeInFlightAloneOverTheQuota(t *testing.T) {
	store := volumeQuota(t, 100, 50)
	clock := &pinnedClock{at: time.Now().UTC()}
	h, err := gateVolume(t, store, clock, "p", 40)
	require.NoError(t, err)
	require.NotNil(t, h)
	defer func() { require.NoError(t, h.Release()) }()
	_, err = testManager(t, store, &bytes.Buffer{}).UpdateProjectBudget("p", BudgetLimitsUpdate{MaxVolumeGB: ptr(80)})
	require.NoError(t, err)
	_, err = gateVolume(t, store, clock, "p", 1)
	overVolume(t, err)
	assert.Contains(t, err.Error(), "the volume recorded and the uploads in flight reach 90.00 GB, so every upload is refused until "+
		"one of them ends and its record counts what it stored, or its reservation expires; retry then")
}

// GateReservations gives each reservation's volume, for `budget status`,
// and none for one that can't be counted, whose loads aren't judged.
func TestGateReservations_GiveEachOnesVolume(t *testing.T) {
	store := volumeQuota(t, 100, 0)
	h, err := gateVolume(t, store, &pinnedClock{at: time.Now().UTC()}, "p", 60)
	require.NoError(t, err)
	require.NotNil(t, h)
	held, err := testManager(t, store, &bytes.Buffer{}).GateReservations("p", false)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.InDelta(t, 60, held[0].VolumeGB, 1e-9)

	h.abandon()
	editReservations(t, store, func(e map[string]any) { e["volume_bytes"] = -1 })
	held, err = testManager(t, store, &bytes.Buffer{}).GateReservations("p", false)
	require.NoError(t, err)
	require.Len(t, held, 1)
	assert.NotEmpty(t, held[0].Unreadable)
	assert.Zero(t, held[0].VolumeGB, "not its loads' 60 GB: it can't be counted")
}
