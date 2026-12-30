package cost

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// recordAt is a minEntry of bytes as objects objects in class, recorded at
// at, with $0.05 of requests ($0.04 net).
func recordAt(class config.StorageClass, bytes, objects int64, at time.Time) AccrualEntry {
	e := minEntry("rec", "p", class, bytes, objects, at)
	e.OneTime = pricelist.NewAmount(0.05, 0.04)
	return e
}

// TestAccrualEntry_StoredBeforeItsRecord pins #3011 in the model: a record
// of a run whose first store is known books the run's whole size from it,
// and a resume's, what its interrupted runs stored from its first run's
// start until then (Earlier). A first store at or after the record, as a
// clock skew can give, is the record's; one not after the first run's start
// is the first run's. Its minimum storage duration and requests stay at the
// record.
func TestAccrualEntry_StoredBeforeItsRecord(t *testing.T) {
	std := config.StorageClassStandard
	since, first, at := day(2026, 11, 15), day(2026, 12, 9), day(2026, 12, 15)
	whole := func(earlier *AccrualEarlier) *AccrualResumed {
		return &AccrualResumed{At: at, StoredBytes: 1000 * gib, Objects: 1000, Earlier: earlier}
	}
	run := func(bytes, objects int64) *ResumedUsage {
		return &ResumedUsage{Since: since, Bytes: bytes, Objects: objects}
	}
	tests := []struct {
		name    string
		from    time.Time
		u       *ResumedUsage
		start   time.Time
		resumed *AccrualResumed
	}{
		{name: "nothing known: from its record", start: at},
		{name: "from its run's first store", from: first, start: first, resumed: whole(nil)},
		{name: "a first store at its record", from: at, start: at},
		{name: "a first store after it, as a skewed clock gives", from: at.Add(time.Hour), start: at},
		{name: "a resume whose own run's first store isn't known, as #2199 books it", u: run(900*gib, 900), start: since,
			resumed: &AccrualResumed{At: at, StoredBytes: 900 * gib, Objects: 900}},
		{name: "a resume from its own run's first store", from: first, u: run(900*gib, 900), start: since,
			resumed: whole(&AccrualEarlier{Until: first, StoredBytes: 900 * gib, Objects: 900})},
		{name: "a resume's own run's first store at its first run's start", from: since, u: run(900*gib, 900), start: since,
			resumed: whole(nil)},
		{name: "a resume's own run's first store before its first run's start", from: since.Add(-time.Hour), u: run(900*gib, 900),
			start: since, resumed: whole(nil)},
		{name: "a resume whose interrupted runs stored it all", from: first, u: run(1000*gib, 1000), start: since, resumed: whole(nil)},
		{name: "a resume told more than it stores, no objects known", from: first, u: run(2000*gib, 0), start: since, resumed: whole(nil)},
		{name: "a resume told of fewer objects", from: first, u: run(2000*gib, 10), start: since,
			resumed: whole(&AccrualEarlier{Until: first, StoredBytes: 1000 * gib, Objects: 10})},
		{name: "a resume's first run after its record: only the first store", from: first,
			u: &ResumedUsage{Since: at.Add(time.Hour), Bytes: 900 * gib}, start: first, resumed: whole(nil)},
		{name: "a resume's runs that stored nothing: only the first store", from: first,
			u: &ResumedUsage{Since: since}, start: first, resumed: whole(nil)},
		{name: "a resume's runs that stored nothing, no first store: from its record", u: &ResumedUsage{Since: since}, start: at},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := recordAt(std, 1000*gib, 1000, at)
			e.storedBefore(tt.from, tt.u)
			require.NoError(t, e.Validate())
			assert.Equal(t, tt.start, e.Start)
			assert.Equal(t, e.Start, e.AccrueFrom, "nothing of it is settled")
			assert.Equal(t, tt.resumed, e.Resumed)
			assert.Equal(t, at, e.recordedAt(), "its record stays where it was made")
		})
	}

	// In a class with a minimum, the minimum counts from the record.
	g := recordAt(config.StorageClassGlacierIR, 1000*gib, 1000, at)
	g.storedBefore(first, run(900*gib, 900))
	require.NoError(t, g.Validate())
	assert.Equal(t, at.AddDate(0, 0, 90), g.minimumEnd())
}

// TestAccrualEntry_AnUploadAccruesFromItsRunsFirstStore is #3011's case: an
// upload whose run stored for ten days before its record books those days,
// in the windows that hold them, where it booked nothing before them. Its
// requests are booked at the record, and its minimum counts from it: data
// deleted before its minimum ends books the rest of it as a record made then
// does, so the entry books more than S3 bills by its size over the days
// before the record (B*(R-FS)), and only in a class with a minimum.
func TestAccrualEntry_AnUploadAccruesFromItsRunsFirstStore(t *testing.T) {
	std, ir := config.StorageClassStandard, config.StorageClassGlacierIR
	first, at := day(2026, 11, 25), day(2026, 12, 5)
	nov, dec := [2]time.Time{day(2026, 11, 1), day(2026, 12, 1)}, [2]time.Time{day(2026, 12, 1), day(2027, 1, 1)}
	full := monthOf(std, 1000*gib, 1000)

	plain := recordAt(std, 1000*gib, 1000, at)
	e := plain
	e.storedBefore(first, nil)
	require.NoError(t, e.Validate())
	assert.Zero(t, plain.Cost(nov[0], nov[1]).Storage, "before #3011, November booked none of what the run stored in it")
	got := e.Cost(nov[0], nov[1])
	assertAmount(t, full.ListCost*6/30, full.NetCost*6/30, got.Storage, "November holds the six days the run stored in it")
	assert.Zero(t, got.Requests, "the requests are booked at the record")
	got = e.Cost(dec[0], dec[1])
	assertAmount(t, full.ListCost, full.NetCost, got.Storage, "December holds all of it")
	assert.Equal(t, e.OneTime, got.Requests)
	assertAmount(t, full.ListCost*27/31, full.NetCost*27/31, plain.Cost(dec[0], dec[1]).Storage,
		"before #3011, December left out the four days before the record")

	// A window that ends between the first store and the record holds the
	// storage, not the requests, which are booked at one time, the record's.
	w := e.Cost(first, at.Add(-time.Hour))
	assert.Positive(t, w.Storage.NetCost)
	assert.Zero(t, w.Requests)

	// The minimum counts from the record: deleted 30 days after it, the
	// entry books the other 60 days as a record made then does, and the
	// storage before the record besides, which S3's minimum, counted from
	// each object's store, would have held. That errs high by at most the
	// entry's size over those days.
	for name, gone := range map[string]time.Time{"before its minimum ends": at.AddDate(0, 0, 30), "after": at.AddDate(0, 0, 120)} {
		g, p := recordAt(ir, 1000*gib, 1000, at), recordAt(ir, 1000*gib, 1000, at)
		g.storedBefore(first, nil)
		g.Closes = []AccrualClose{{ID: "gone", At: gone, Whole: true, Reason: CloseDelete}}
		p.Closes = g.Closes
		require.NoError(t, g.Validate())
		all := [2]time.Time{day(2026, 1, 1), day(2028, 1, 1)}
		with, without := g.Cost(all[0], all[1]), p.Cost(all[0], all[1])
		assertSameCost(t, AccrualCost{EarlyDeletion: without.EarlyDeletion, Requests: without.Requests},
			AccrualCost{EarlyDeletion: with.EarlyDeletion, Requests: with.Requests}, name+": its minimum and requests, from the record")
		before := g.Cost(first, at).Storage
		assertAmount(t, without.Storage.ListCost+before.ListCost, without.Storage.NetCost+before.NetCost, with.Storage,
			name+": and the storage before the record")
		month := monthOf(ir, 1000*gib, 1000)
		months := storageMonths(first, at)
		assertAmount(t, month.ListCost*months, month.NetCost*months, before, name+": its size over the days before the record")
	}
}

// TestAccrualEntry_AResumesOwnRunAccruesFromItsFirstStore: a resume's
// record of the whole upload books what its interrupted runs stored from
// the first run's start until its own run's first store (Earlier), its
// whole size from then, and from its record on, which is no lower than
// #2199's, which booked only what the interrupted runs stored until the
// record, in any window. It books the same once settled, and survives the
// store's encoding.
func TestAccrualEntry_AResumesOwnRunAccruesFromItsFirstStore(t *testing.T) {
	std := config.StorageClassStandard
	since, first, at := day(2026, 11, 15), day(2026, 12, 9), day(2026, 12, 15)
	e := recordAt(std, 1000*gib, 1000, at)
	e.storedBefore(first, &ResumedUsage{Since: since, Bytes: 900 * gib, Objects: 900})
	require.NoError(t, e.Validate())
	require.NotNil(t, e.Resumed.Earlier)
	part, full := monthOf(std, 900*gib, 900), monthOf(std, 1000*gib, 1000)

	assertAmount(t, part.ListCost*16/30, part.NetCost*16/30, e.Cost(day(2026, 11, 1), day(2026, 12, 1)).Storage,
		"November holds what the interrupted runs stored, from the 15th")
	dec := e.Cost(day(2026, 12, 1), day(2027, 1, 1))
	assertAmount(t, part.ListCost*8/31+full.ListCost*23/31, part.NetCost*8/31+full.NetCost*23/31, dec.Storage,
		"December holds that to the 9th, and the whole upload from it")
	assert.Equal(t, e.OneTime, dec.Requests)

	old := recordAt(std, 1000*gib, 1000, at)
	old.storedBefore(time.Time{}, &ResumedUsage{Since: since, Bytes: 900 * gib, Objects: 900})
	assertAmount(t, part.ListCost*14/31+full.ListCost*17/31, part.NetCost*14/31+full.NetCost*17/31,
		old.Cost(day(2026, 12, 1), day(2027, 1, 1)).Storage, "#2199 booked only the part until the record")

	l := AccrualLedger{Entries: []AccrualEntry{e}}
	for _, boundary := range []time.Time{day(2026, 12, 1), day(2027, 1, 1)} {
		settled, err := l.Settle(boundary, day(2027, 1, 20))
		require.NoError(t, err)
		require.NoError(t, settled.Validate())
		for _, w := range [][2]time.Time{{day(2026, 11, 1), day(2026, 12, 1)}, {day(2026, 12, 1), day(2027, 1, 1)},
			{day(2026, 12, 5), day(2026, 12, 12)}, {day(2026, 11, 20), day(2027, 1, 20)}} {
			assertSameCost(t, l.ProjectCost("p", w[0], w[1]), settled.ProjectCost("p", w[0], w[1]),
				boundary.Format(time.DateOnly)+" "+w[0].Format(time.DateOnly))
		}
	}

	data, err := json.Marshal(e)
	require.NoError(t, err)
	var back AccrualEntry
	require.NoError(t, json.Unmarshal(data, &back))
	assert.Equal(t, e.Resumed, back.Resumed)
}

// TestAccrualEntry_ValidateRefusesAnEarlierItCantBook: a resume's own run
// that began storing at or before the entry's start, or at or after its
// record, or a size that is negative or more than what the entry stores
// from then, isn't one.
func TestAccrualEntry_ValidateRefusesAnEarlierItCantBook(t *testing.T) {
	std := config.StorageClassStandard
	since, first, at := day(2026, 11, 15), day(2026, 12, 9), day(2026, 12, 15)
	for name, x := range map[string]AccrualEarlier{
		"at its start":          {Until: since, StoredBytes: gib},
		"before it":             {Until: since.Add(-time.Hour), StoredBytes: gib},
		"at its record":         {Until: at, StoredBytes: gib},
		"after it":              {Until: at.Add(time.Hour), StoredBytes: gib},
		"negative bytes":        {Until: first, StoredBytes: -1},
		"negative objects":      {Until: first, StoredBytes: gib, Objects: -1},
		"more bytes than after": {Until: first, StoredBytes: 1001 * gib},
		"more objects":          {Until: first, StoredBytes: gib, Objects: 1001},
	} {
		e := resumedEntry(std, 1000*gib, 1000, 1000*gib, 1000, since, at)
		e.Resumed.Earlier = &x
		assert.Error(t, e.Validate(), name)
	}
	e := resumedEntry(std, 1000*gib, 1000, 1000*gib, 1000, since, at)
	e.Resumed.Earlier = &AccrualEarlier{Until: first, StoredBytes: 900 * gib, Objects: 900}
	assert.NoError(t, e.Validate())
}

// TestAccrualFormat_EarlierBillsNoLowerWithout: a build from v0.53.0 to
// v0.56.0 reads an entry with Resumed but not its Earlier (#3011), and books
// Resumed's size from Start. That is never lower, in any window, in any
// component, so Earlier needs no format of its own.
func TestAccrualFormat_EarlierBillsNoLowerWithout(t *testing.T) {
	since, first, at := day(2026, 11, 15), day(2026, 12, 9), day(2026, 12, 15)
	var entries []AccrualEntry
	for _, class := range []config.StorageClass{config.StorageClassStandard, config.StorageClassGlacierIR, config.StorageClassDeepArchive} {
		for _, gone := range []time.Time{{}, at.AddDate(0, 0, 20), at.AddDate(0, 0, 200)} {
			e := recordAt(class, 1000*gib, 1000, at)
			e.storedBefore(first, &ResumedUsage{Since: since, Bytes: 600 * gib, Objects: 600})
			require.NotNil(t, e.Resumed.Earlier)
			if !gone.IsZero() {
				e.Closes = []AccrualClose{{ID: "gone", At: gone, Whole: true, Reason: CloseDelete}}
			}
			require.NoError(t, e.Validate())
			entries = append(entries, e)
		}
	}
	var windows [][2]time.Time
	for m := day(2026, 10, 1); m.Before(day(2027, 9, 1)); m = m.AddDate(0, 1, 0) {
		windows = append(windows, [2]time.Time{m, m.AddDate(0, 1, 0)})
	}
	for d := day(2026, 11, 1); d.Before(day(2027, 2, 1)); d = d.AddDate(0, 0, 2) {
		windows = append(windows, [2]time.Time{d, d.AddDate(0, 0, 7)}, [2]time.Time{d, d.AddDate(0, 0, 30)})
	}
	windows = append(windows, [2]time.Time{day(2026, 1, 1), day(2029, 1, 1)})
	noLower := func(t *testing.T, with, without pricelist.Amount, msg string) {
		t.Helper()
		assert.GreaterOrEqual(t, without.ListCost, with.ListCost-1e-12, "%s: list", msg)
		assert.GreaterOrEqual(t, without.NetCost, with.NetCost-1e-12, "%s: net", msg)
	}
	for _, e := range entries {
		without := e
		r := *e.Resumed
		r.Earlier = nil
		without.Resumed = &r
		require.NoError(t, without.Validate())
		for _, w := range windows {
			msg := string(e.Class) + " " + w[0].Format(time.DateOnly) + ".." + w[1].Format(time.DateOnly)
			a, b := e.Cost(w[0], w[1]), without.Cost(w[0], w[1])
			noLower(t, a.Storage, b.Storage, msg+": storage")
			noLower(t, a.Requests, b.Requests, msg+": requests")
			noLower(t, a.EarlyDeletion, b.EarlyDeletion, msg+": early deletion")
		}
	}
}

// TestAccrualFormat_AnUploadsFirstStoreIsFormat2 pins why a STANDARD
// upload's record is format 2 once it books its run's first store (#3011),
// and no longer shared with v0.52.x or v0.53.0, which read format 1 alone.
// Without Resumed, the entry's record is taken to have been made at its
// first store: its requests move into that window, budget reconcile's
// --min-age takes it for older than it is, and an adoption matches it at
// that time. A plain record is format 1, as before.
func TestAccrualFormat_AnUploadsFirstStoreIsFormat2(t *testing.T) {
	first, at := day(2026, 11, 25), day(2026, 12, 5)
	plain := recordAt(config.StorageClassStandard, 1000*gib, 1000, at)
	assert.Equal(t, 1, plain.format(), "a record with no first store, as before")
	e := plain
	e.storedBefore(first, nil)
	assert.Equal(t, 2, e.format())
	assert.Equal(t, 2, docFormat(accrualDoc{Entries: []AccrualEntry{plain, e}}), "the document that holds it")

	dropped := e
	dropped.Resumed = nil
	require.NoError(t, dropped.Validate())
	assert.Equal(t, first, dropped.recordedAt(), "without it, its record is taken to be its first store")
	cutoff := at.Add(-time.Hour) // --min-age's, an hour before the record
	assert.True(t, e.recentAt(cutoff), "recent for --min-age from its record")
	assert.False(t, dropped.recentAt(cutoff), "without it, older than it is")
	assert.Equal(t, e.OneTime, dropped.Cost(day(2026, 11, 1), day(2026, 12, 1)).Requests, "and its requests in November's window")
	assert.Zero(t, e.Cost(day(2026, 11, 1), day(2026, 12, 1)).Requests, "not the record's, December's")
}

// TestManager_RecordsAnUploadFromItsRunsFirstStore pins #3011 at the
// record: a record that gives its run's first store (ClassUsage.StoredFrom)
// books the class's whole size from then; one at or after the record, as a
// clock gone back gives, books it from the record; and a resume's gives what
// its interrupted runs stored until its own run's first store.
func TestManager_RecordsAnUploadFromItsRunsFirstStore(t *testing.T) {
	ctx := context.Background()
	record := func(t *testing.T, u ClassUsage) AccrualEntry {
		t.Helper()
		isolateBudgetStore(t)
		m, err := NewManager(testCostConfig(), aws.Config{}, nil)
		require.NoError(t, err)
		require.NoError(t, m.SetProjectBudget("p", 100, 0, 0.8, 0.8))
		u.StorageClass, u.SizeBytes, u.Objects, u.Location = config.StorageClassStandard, 100*gib, 1000, "s3://b/p"
		require.NoError(t, m.RecordCompletedUploadByClass(ctx, "u", []ClassUsage{u}, "us-east-1", "u", "p", nil))
		again, err := NewManager(testCostConfig(), aws.Config{}, nil)
		require.NoError(t, err)
		l := again.AccrualLedger()
		require.Len(t, l.Entries, 1)
		recs := again.GetReporter().SnapshotRecords()
		require.Len(t, recs, 1)
		assert.True(t, recs[0].Timestamp.Equal(l.Entries[0].recordedAt()), "the record is dated at the record, as any upload's")
		return l.Entries[0]
	}
	now := time.Now().UTC()

	t.Run("from its first store", func(t *testing.T) {
		from := now.Add(-6 * 24 * time.Hour)
		e := record(t, ClassUsage{StoredFrom: from})
		require.NotNil(t, e.Resumed)
		assert.True(t, e.Start.Equal(from), "from its first store, %s, not %s", from, e.Start)
		assert.True(t, e.Resumed.At.After(from.Add(6*24*time.Hour-time.Minute)), "recorded now")
		assert.EqualValues(t, 100*gib, e.Resumed.StoredBytes, "its whole size")
		assert.EqualValues(t, 1000, e.Resumed.Objects)
		assert.Nil(t, e.Resumed.Earlier)
		assert.Equal(t, 2, e.format())
	})
	t.Run("a first store after its record", func(t *testing.T) {
		e := record(t, ClassUsage{StoredFrom: now.Add(time.Hour)})
		assert.Nil(t, e.Resumed, "from its record")
		assert.True(t, e.Start.Before(now.Add(time.Hour)))
	})
	t.Run("none known", func(t *testing.T) {
		assert.Nil(t, record(t, ClassUsage{}).Resumed, "from its record, as before #3011")
	})
	t.Run("a resume", func(t *testing.T) {
		since, from := now.Add(-30*24*time.Hour), now.Add(-2*24*time.Hour)
		e := record(t, ClassUsage{StoredFrom: from, Resumed: &ResumedUsage{Since: since, Bytes: 90 * gib, Objects: 900}})
		require.NotNil(t, e.Resumed)
		assert.True(t, e.Start.Equal(since), "from its first run's start")
		assert.EqualValues(t, 100*gib, e.Resumed.StoredBytes)
		require.NotNil(t, e.Resumed.Earlier)
		assert.True(t, e.Resumed.Earlier.Until.Equal(from), "what the interrupted runs stored, until its own run's first store")
		assert.EqualValues(t, 90*gib, e.Resumed.Earlier.StoredBytes)
		assert.EqualValues(t, 900, e.Resumed.Earlier.Objects)
	})
}

// TestPlanReconcile_AdoptsUndatedDataFromTheSnapshot: --adopt dates data
// no entry of its upload counted from its earliest object's LastModified
// (#3011, TestPlanReconcile_Untracked); a listing that gives no
// LastModified dates it from the snapshot, as before.
func TestPlanReconcile_AdoptsUndatedDataFromTheSnapshot(t *testing.T) {
	stored := recordedAt.Add(time.Hour)
	for name, tt := range map[string]struct {
		data  map[string]ListedClass
		start time.Time
	}{
		"dated":   {data: datedAt(dataIn("STANDARD", gib, 2), stored, stored), start: stored},
		"undated": {data: undated(dataIn("STANDARD", gib, 2)), start: reconcileAt},
	} {
		t.Run(name, func(t *testing.T) {
			listing := []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{
				"up-done": {Data: tt.data, Manifest: true, Newest: stored}})}
			out, rep := planOf(t, ReconcileRequest{MinAge: DefaultReconcileMinAge, Listings: listing, Project: "p", Adopt: true})
			require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep))
			assert.Equal(t, tt.start, entryByID(t, out, rep.Changes[0].EntryID).Start)
			require.NoError(t, out.Validate())
		})
	}
}

// TestPlanReconcile_AnAdoptionDatedFromLastModifiedIsOpenedAtItsSnapshot
// pins #3011's review, round 2: an adoption dated from its earliest
// object's LastModified starts there, but was opened at the snapshot, from
// a listing made then, and what asks when an entry was opened reads that.
// Within --min-age of it, a second reconcile takes it for recent, and a
// deletion dated before it leaves it, as it leaves any entry a listing
// measured after the deletion. Before, they read its start: a reconcile
// five minutes later closed it as gone from a listing that didn't show it
// yet, and a deletion dated the day before closed data still stored, both
// erring low. It is format 3, which no release before this one reads: they
// read an entry reconcile opened as opened at its start.
func TestPlanReconcile_AnAdoptionDatedFromLastModifiedIsOpenedAtItsSnapshot(t *testing.T) {
	stored := recordedAt.Add(time.Hour) // storedUpload's
	listing := []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{"up-done": storedUpload(dataIn("STANDARD", 2*gib, 2))})}
	out, rep := planOf(t, ReconcileRequest{MinAge: DefaultReconcileMinAge, Listings: listing, Project: "p", Adopt: true})
	require.Equal(t, []ReconcileCode{ReconcileAdopted}, codesOf(rep))
	id := rep.Changes[0].EntryID
	n := entryByID(t, out, id)
	require.Equal(t, stored, n.Start, "from its earliest object's LastModified")
	assert.Equal(t, reconcileAt, n.recordedAt(), "opened at the snapshot")
	assert.Equal(t, 3, n.format())
	month := n.monthly(2*gib, 2)
	months := storageMonths(stored, reconcileAt)
	assertAmount(t, month.ListCost*months, month.NetCost*months, n.Cost(stored, reconcileAt).Storage, "its storage before the snapshot")

	gone := []ReconcileListing{listingAt(testLocation, map[string]ListedUpload{})}
	again, _ := planLedger(t, out, ReconcileRequest{At: reconcileAt.Add(5 * time.Minute), Listings: gone})
	assert.Empty(t, entryByID(t, again, id).Closes, "recent for --min-age from its snapshot, not its start")

	deleted, drep, err := planDeletion(out, partialDeletion("up-done", ClosePrune, map[string]DeletedClass{
		"STANDARD": {DeletedBytes: gib, DeletedObjects: 1, RemainingBytes: gib, RemainingObjects: 1},
	}), reconcileAt.AddDate(0, 0, -1))
	require.NoError(t, err)
	assert.Equal(t, []DeletionCode{DeletionMeasured}, leftCodes(drep), "a listing after the deletion measured it")
	assert.Empty(t, entryByID(t, deleted, id).Closes)
}

// TestApplyOwnEntries_ARecordsEntryTakesOverAnAdoptionSettledPastIt pins
// #3011's review, round 2, for the interleaving a shared store allows: B
// loads the store between A's save of a record and A's save of its entry,
// adopts the record, from its time, and settles the adoption past it. A's
// entry, from its run's first store, takes the adoption over. The stretch
// from that first store to the record is folded into the digest, as the
// adoption's own stretch was, so every window books what A's entry would
// have booked unsettled. Before, the entry took the adoption's settled
// accrual over, and the stretch before the record was in no window.
func TestApplyOwnEntries_ARecordsEntryTakesOverAnAdoptionSettledPastIt(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	at := day(2027, 1, 3)
	r := legacyRecord("j1", "p", "STANDARD", 1000*gib, at)
	adopted := p.adoptedEntry(r, nil, adoptNow)
	require.Equal(t, at, adopted.Start)
	settled, err := AccrualLedger{Entries: []AccrualEntry{adopted}}.Settle(day(2027, 3, 1), day(2027, 4, 15))
	require.NoError(t, err)
	require.Equal(t, day(2027, 3, 1), entriesByID(t, settled)[adopted.ID].AccrueFrom, "settled past the record, or the case tests nothing")

	own := NewAccrualEntry(r, 1000, tableRate(config.StorageClassStandard, 1), pricelist.NewAmount(0.01, 0.01), AccrualFromRecord)
	own.storedBefore(day(2026, 12, 24), nil)
	require.NoError(t, own.Validate())
	got, err := applyOwnEntries(settled, []AccrualEntry{own}, LedgerState{Records: []CostRecord{r}})
	require.NoError(t, err)
	require.NoError(t, got.Validate())
	unsettled := AccrualLedger{Entries: []AccrualEntry{own}}
	for _, w := range [][2]time.Time{{day(2026, 12, 1), day(2027, 1, 1)}, {day(2027, 1, 1), day(2027, 2, 1)},
		{day(2026, 12, 24), day(2027, 1, 4)}, {day(2026, 12, 1), day(2027, 5, 1)}} {
		assertSameCost(t, unsettled.ProjectCost("p", w[0], w[1]), got.ProjectCost("p", w[0], w[1]),
			w[0].Format(time.DateOnly)+".."+w[1].Format(time.DateOnly))
	}
}
