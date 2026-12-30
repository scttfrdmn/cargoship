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

// resumedEntry is a minEntry of full bytes as objects objects in class,
// whose interrupted runs stored part bytes as partObjects objects from start
// until at, when a resume recorded it (#2199).
func resumedEntry(class config.StorageClass, full, objects, part, partObjects int64, start, at time.Time) AccrualEntry {
	e := minEntry("resumed", "p", class, full, objects, start)
	e.OneTime = pricelist.NewAmount(0.05, 0.04)
	e.Resumed = &AccrualResumed{At: at, StoredBytes: part, Objects: partObjects}
	return e
}

// TestAccrualEntry_AResumedUploadAccruesWhatItsFirstRunStoredFromThen pins
// #2199 in the model: a resumed upload's entry stores what its interrupted
// runs stored from its Start, when the first run started, until the record,
// and its whole size from then. An interruption that spans a window
// boundary books the earlier window's share. Its minimum storage duration
// and its requests count from the record.
func TestAccrualEntry_AResumedUploadAccruesWhatItsFirstRunStoredFromThen(t *testing.T) {
	std, ir := config.StorageClassStandard, config.StorageClassGlacierIR
	start, at := day(2026, 11, 15), day(2026, 12, 15)
	e := resumedEntry(std, 1000*gib, 1000, 900*gib, 900, start, at)
	require.NoError(t, e.Validate())
	part, full := monthOf(std, 900*gib, 900), monthOf(std, 1000*gib, 1000)

	nov := e.Cost(day(2026, 11, 1), day(2026, 12, 1))
	assertAmount(t, part.ListCost*16/30, part.NetCost*16/30, nov.Storage, "November holds the first run's part from the 15th, 16 days")
	assert.Zero(t, nov.Requests, "the requests are booked at the record")
	dec := e.Cost(day(2026, 12, 1), day(2027, 1, 1))
	assertAmount(t, part.ListCost*14/31+full.ListCost*17/31, part.NetCost*14/31+full.NetCost*17/31, dec.Storage,
		"December holds the part to the 15th, and the whole upload from it")
	assert.Equal(t, e.OneTime, dec.Requests)

	// Its minimum counts from the record: GLACIER_IR deleted 30 days after
	// it books the other 60 days.
	g := resumedEntry(ir, 1000*gib, 1000, 900*gib, 900, start, at)
	gone := at.AddDate(0, 0, 30)
	g.Closes = []AccrualClose{{ID: "gone", At: gone, Whole: true, Reason: CloseDelete}}
	require.NoError(t, g.Validate())
	plain := minEntry("plain", "p", ir, 1000*gib, 1000, at)
	plain.Closes = g.Closes
	want := plain.Cost(gone, gone.AddDate(0, 0, 1)).EarlyDeletion
	require.Positive(t, want.ListCost)
	assertAmount(t, want.ListCost, want.NetCost, g.Cost(gone, gone.AddDate(0, 0, 1)).EarlyDeletion, "the rest of the minimum, from the record")
	assert.Equal(t, at.AddDate(0, 0, 90), g.minimumEnd())

	// A close dated before the record takes effect there.
	early := resumedEntry(std, 1000*gib, 1000, 900*gib, 900, start, at)
	early.Closes = []AccrualClose{{ID: "skewed", At: at.Add(-time.Minute), Whole: true, Reason: CloseDelete}}
	require.NoError(t, early.Validate())
	end, closed := early.ClosedAt()
	require.True(t, closed)
	assert.Equal(t, at, end)
	assertAmount(t, part.ListCost*16/30, part.NetCost*16/30, early.Cost(day(2026, 11, 1), day(2026, 12, 1)).Storage, "the part before it")

	// Settled across the interruption, it books the same in every window.
	l := AccrualLedger{Entries: []AccrualEntry{e}}
	settled, err := l.Settle(day(2026, 12, 1), day(2027, 1, 20))
	require.NoError(t, err)
	require.NoError(t, settled.Validate())
	for _, w := range [][2]time.Time{{day(2026, 11, 1), day(2026, 12, 1)}, {day(2026, 12, 1), day(2027, 1, 1)}, {day(2026, 11, 20), day(2026, 12, 20)}} {
		assertSameCost(t, l.ProjectCost("p", w[0], w[1]), settled.ProjectCost("p", w[0], w[1]), w[0].Format(time.DateOnly))
	}

	// It survives the store's encoding.
	data, err := json.Marshal(e)
	require.NoError(t, err)
	var back AccrualEntry
	require.NoError(t, json.Unmarshal(data, &back))
	assert.Equal(t, e.Resumed, back.Resumed)
}

// TestAccrualEntry_ValidateRefusesAResumedPartItCantBook: a record before
// its start, a size above the entry's own, or a negative one isn't one.
func TestAccrualEntry_ValidateRefusesAResumedPartItCantBook(t *testing.T) {
	std := config.StorageClassStandard
	start, at := day(2026, 11, 15), day(2026, 12, 15)
	for name, r := range map[string]AccrualResumed{
		"recorded at its start":   {At: start, StoredBytes: gib},
		"recorded before it":      {At: start.Add(-time.Hour), StoredBytes: gib},
		"more bytes than its own": {At: at, StoredBytes: 1001 * gib},
		"more objects":            {At: at, StoredBytes: gib, Objects: 1001},
		"negative":                {At: at, StoredBytes: -1},
	} {
		e := resumedEntry(std, 1000*gib, 1000, 0, 0, start, at)
		e.Resumed = &r
		assert.Error(t, e.Validate(), name)
	}
	e := resumedEntry(std, 1000*gib, 1000, 900*gib, 900, start, at)
	e.Origin = AccrualAdopted
	assert.Error(t, e.Validate(), "only an upload's record, its continuation, or a reconcile's adoption dated before its snapshot, is resumed")
}

// TestManager_RecordsAResumedUploadFromItsFirstRun pins #2199 at the record:
// a resume's record of the whole upload gives what its interrupted runs
// stored, and since when, and its entry books that from then. Recorded from
// the record's time, the storage between the interruption and the resume
// was never booked.
func TestManager_RecordsAResumedUploadFromItsFirstRun(t *testing.T) {
	isolateBudgetStore(t)
	ctx := context.Background()
	m, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	require.NoError(t, m.SetProjectBudget("p", 100, 0, 0.8, 0.8))
	since := time.Now().UTC().Add(-30 * 24 * time.Hour)
	usage := []ClassUsage{{StorageClass: config.StorageClassStandard, SizeBytes: 100 * gib, Objects: 1000,
		Location: "s3://b/p", Resumed: &ResumedUsage{Since: since, Bytes: 90 * gib, Objects: 900}}}
	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "u", usage, "us-east-1", "u", "p", nil))

	again, err := NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	l := again.AccrualLedger()
	require.Len(t, l.Entries, 1)
	e := l.Entries[0]
	require.NotNil(t, e.Resumed, "the entry records what the interrupted runs stored")
	assert.True(t, e.Start.Equal(since), "it accrues from the first run's start, %s, not %s", since, e.Start)
	assert.True(t, e.Resumed.At.After(since.Add(29*24*time.Hour)), "recorded now")
	assert.EqualValues(t, 90*gib, e.Resumed.StoredBytes)
	assert.EqualValues(t, 900, e.Resumed.Objects)
	part := e.monthly(90*gib, 900)
	got := l.ProjectCost("p", since, e.Resumed.At).Storage
	months := storageMonths(since, e.Resumed.At)
	assertAmount(t, part.ListCost*months, part.NetCost*months, got, "the 90 GiB the first run stored, over the interruption")
	assert.Positive(t, got.NetCost)

	// Its record is dated at the record, as any upload's: what the volume
	// quota and the legacy reports count.
	recs := again.GetReporter().SnapshotRecords()
	require.Len(t, recs, 1)
	assert.True(t, recs[0].Timestamp.Equal(e.Resumed.At))
	assert.Equal(t, AccrualID(recs[0]), e.ID)

	// It is recent for reconcile's --min-age from its record, not its start.
	assert.True(t, e.recentAt(e.Resumed.At.Add(-time.Minute)))

	// Given more than the class stores, it books no more than the class.
	isolateBudgetStore(t)
	m, err = NewManager(testCostConfig(), aws.Config{}, nil)
	require.NoError(t, err)
	usage[0].Resumed = &ResumedUsage{Since: since, Bytes: 500 * gib}
	require.NoError(t, m.RecordCompletedUploadByClass(ctx, "v", usage, "us-east-1", "v", "p", nil))
	e = m.AccrualLedger().Entries[0]
	require.NotNil(t, e.Resumed)
	assert.EqualValues(t, 100*gib, e.Resumed.StoredBytes)
	assert.EqualValues(t, 1000, e.Resumed.Objects, "not known, so all of them")
}

// TestMergeEntry_AResumedRecordTakesOverItsRecordsAdoption: a save that
// adopted the resume's record before its entry was saved dated the adoption
// at the record; the entry written with the record takes it over, from the
// first run's start.
func TestMergeEntry_AResumedRecordTakesOverItsRecordsAdoption(t *testing.T) {
	std := config.StorageClassStandard
	start, at := day(2026, 11, 15), day(2026, 12, 15)
	own := resumedEntry(std, 1000*gib, 1000, 900*gib, 900, start, at)
	adoption := minEntry("resumed", "p", std, 1000*gib, 0, at)
	adoption.Origin = AccrualAdopted
	merged, err := mergeEntry(adoption, own)
	require.NoError(t, err)
	assert.Equal(t, start, merged.Start)
	assert.Equal(t, start, merged.AccrueFrom, "nothing of it was settled")
	assert.Equal(t, own.Resumed, merged.Resumed)
	require.NoError(t, merged.Validate())
}

// TestProjectWindow_CountsWhatAResumesInterruptedRunsStored pins #2199 at
// the gate: what the interrupted runs stored, which no record counts yet, is
// projected from the first run's start, or the window's when that is later,
// as the resume's record books it.
func TestProjectWindow_CountsWhatAResumesInterruptedRunsStored(t *testing.T) {
	std := config.StorageClassStandard
	at := day(2026, 12, 15)
	part := monthOf(std, 900*gib, 900)
	u := NewUpload{Class: std, Bytes: 900 * gib, Objects: 900, Rate: tableRate(std, 0.8), OneTime: pricelist.NewAmount(0.05, 0.04),
		StoredSince: day(2026, 11, 15)}
	dec := Window{Type: WindowMonthly, Start: day(2026, 12, 1), End: day(2027, 1, 1)}
	p, err := AccrualLedger{}.ProjectWindow(dec, "p", false, at, u)
	require.NoError(t, err)
	assertAmount(t, part.ListCost, part.NetCost, p.New, "all of December: it was stored before the window")
	assert.Equal(t, u.OneTime, p.NewOneTime)

	life := Window{Type: WindowLifetime}
	p, err = AccrualLedger{}.ProjectWindow(life, "p", false, at, u)
	require.NoError(t, err)
	months := storageMonths(u.StoredSince, monthAfter(at))
	assertAmount(t, part.ListCost*months, part.NetCost*months, p.New, "a lifetime window, from the first run's start")

	// One stored at the projection's time is data yet to store.
	u.StoredSince = at
	p, err = AccrualLedger{}.ProjectWindow(dec, "p", false, at, u)
	require.NoError(t, err)
	assertAmount(t, part.ListCost*17/31, part.NetCost*17/31, p.New, "from the projection's time")
}
