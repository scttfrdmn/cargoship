package cost

import (
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// projectedAt is when the projection tests gate an upload: 15 January 2027
// at noon, with 14.5 of January's 31 days behind it and 16.5 ahead.
var projectedAt = time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)

// january is the monthly window that holds projectedAt.
var january = Window{Type: WindowMonthly, Start: day(2027, 1, 1), End: day(2027, 2, 1)}

// gatedUpload is an upload of bytes as objects objects in class, at the
// table's rates with net at 80% of list, with $0.05 of requests ($0.04 net).
func gatedUpload(class config.StorageClass, bytes, objects int64) NewUpload {
	return NewUpload{Class: class, Bytes: bytes, Objects: objects, Rate: tableRate(class, 0.8), OneTime: pricelist.NewAmount(0.05, 0.04)}
}

// monthOf is a calendar month of bytes stored as objects objects in class,
// at the table's rates with net at 80% of list (AccrualEntry.monthly).
func monthOf(class config.StorageClass, bytes, objects int64) pricelist.Amount {
	e := testEntry("month", "p", class, bytes, objects, day(2027, 1, 1))
	return e.monthly(bytes, objects)
}

// minEntry is testEntry with its class's minimum storage duration.
func minEntry(id, project string, class config.StorageClass, bytes, objects int64, start time.Time) AccrualEntry {
	e := testEntry(id, project, class, bytes, objects, start)
	e.MinDays = pricingfallback.MinStorageDays(class)
	return e
}

// TestProjectWindow: a window's projected total at t is what it accrued
// before t, what the data stored at t accrues to the window's end, and the
// new upload to the window's end with its requests, each with what a delete
// at t can't avoid, through its minimum's end or the window's (#1475, #1444
// §3.2). A lifetime window projects existing data and the new upload a
// month ahead or to the minimum's end, whichever is later (P3, #1987 review
// I1).
func TestProjectWindow(t *testing.T) {
	std, deep, ir := config.StorageClassStandard, config.StorageClassDeepArchive, config.StorageClassGlacierIR
	std100, std50 := monthOf(std, 100*gib, 1000), monthOf(std, 50*gib, 500)
	deepTiB := monthOf(deep, 1024*gib, 1000)
	ir100 := monthOf(ir, 100*gib, 1000)
	oneTime := pricelist.NewAmount(0.05, 0.04)
	none := pricelist.Amount{}

	deleted := minEntry("deleted", "p1", ir, 100*gib, 1000, day(2027, 1, 1))
	deleted.Closes = []AccrualClose{{ID: "d1", At: day(2027, 1, 10), Whole: true, Reason: CloseDelete}}
	// 2,000 empty objects in STANDARD_IA are billed at its 128 KB minimum
	// each, at the table's rate, net at 80% of list.
	iaEmpty := 2000 * 128.0 / (1 << 20) * pricingfallback.StoragePrice(config.StorageClassStandardIA)
	iaEmptyMonth := pricelist.NewAmount(iaEmpty, 0.8*iaEmpty)
	deletedLater := minEntry("deleted-later", "p1", ir, 100*gib, 1000, day(2027, 1, 12))
	deletedLater.Closes = []AccrualClose{{ID: "d2", At: day(2027, 1, 14), Whole: true, Reason: CloseDelete}}
	ahead := testEntry("ahead", "p1", std, 100*gib, 1000, day(2027, 1, 16))
	ahead.OneTime = pricelist.NewAmount(0.02, 0.016)
	fixedToTomorrow := Window{Type: WindowFixed, Start: day(2027, 1, 1), End: day(2027, 1, 17)} // its last day is the 16th
	lifetime := Window{Type: WindowLifetime}

	tests := []struct {
		name    string
		entries []AccrualEntry
		w       Window
		at      time.Time
		upload  NewUpload
		budget  float64
		// over is whether accrued, accrued plus existing, and the total are
		// each over the budget, at net.
		over                        [3]bool
		accrued, existing, existCom pricelist.Amount
		newer, newCom               pricelist.Amount
		end, newEnd                 time.Time
		// existEnd is where existing data is projected to, when it isn't end.
		existEnd time.Time
	}{
		{
			name:    "accrued alone is under the budget, but the projection is over",
			entries: []AccrualEntry{testEntry("old", "p1", std, 100*gib, 1000, day(2027, 1, 1))},
			w:       january, at: projectedAt, upload: gatedUpload(std, 50*gib, 500), budget: 2.00,
			over:    [3]bool{false, false, true},
			accrued: std100.Times(14.5 / 31), existing: std100.Times(16.5 / 31), existCom: none,
			newer: std50.Times(16.5 / 31), newCom: none,
			end: january.End, newEnd: january.End,
		},
		{
			name:    "existing data alone reaches the budget, so any upload is over",
			entries: []AccrualEntry{testEntry("old", "p1", std, 100*gib, 1000, day(2027, 1, 1))},
			w:       january, at: projectedAt, upload: gatedUpload(std, 50*gib, 500), budget: 1.50,
			over:    [3]bool{false, true, true},
			accrued: std100.Times(14.5 / 31), existing: std100.Times(16.5 / 31), existCom: none,
			newer: std50.Times(16.5 / 31), newCom: none,
			end: january.End, newEnd: january.End,
		},
		{
			name:    "at the window's first instant nothing has accrued, and all of it is ahead",
			entries: []AccrualEntry{testEntry("old", "p1", std, 100*gib, 1000, day(2026, 12, 1))},
			w:       january, at: january.Start, upload: gatedUpload(std, 50*gib, 500), budget: 3.00,
			over:    [3]bool{false, false, false},
			accrued: none, existing: std100, existCom: none,
			newer: std50, newCom: none,
			end: january.End, newEnd: january.End,
		},
		{
			// 25 July 2026 + 180 days is 21 January 2027: 5.5 days after t.
			name:    "a DEEP_ARCHIVE minimum ending inside a monthly window is committed to its end; the new upload's, past the window, to the window's",
			entries: []AccrualEntry{minEntry("deep", "p1", deep, 1024*gib, 1000, day(2026, 7, 25))},
			w:       january, at: projectedAt, upload: gatedUpload(deep, 1024*gib, 1000), budget: 10,
			over:    [3]bool{false, false, false},
			accrued: deepTiB.Times(14.5 / 31), existing: deepTiB.Times(16.5 / 31), existCom: deepTiB.Times(5.5 / 31),
			newer: deepTiB.Times(16.5 / 31), newCom: deepTiB.Times(16.5 / 31),
			end: january.End, newEnd: january.End,
		},
		{
			name:    "a fixed window ending tomorrow projects only to its end",
			entries: []AccrualEntry{minEntry("ir", "p1", ir, 100*gib, 1000, day(2027, 1, 1))},
			w:       fixedToTomorrow, at: projectedAt, upload: gatedUpload(ir, 100*gib, 1000), budget: 0.40,
			over:    [3]bool{false, false, false},
			accrued: ir100.Times(14.5 / 31), existing: ir100.Times(1.5 / 31), existCom: ir100.Times(1.5 / 31),
			newer: ir100.Times(1.5 / 31), newCom: ir100.Times(1.5 / 31),
			end: fixedToTomorrow.End, newEnd: fixedToTomorrow.End,
		},
		{
			name:    "the same upload in a monthly window projects to the month's end, and is over",
			entries: []AccrualEntry{minEntry("ir", "p1", ir, 100*gib, 1000, day(2027, 1, 1))},
			w:       january, at: projectedAt, upload: gatedUpload(ir, 100*gib, 1000), budget: 0.40,
			over:    [3]bool{false, false, true},
			accrued: ir100.Times(14.5 / 31), existing: ir100.Times(16.5 / 31), existCom: ir100.Times(16.5 / 31),
			newer: ir100.Times(16.5 / 31), newCom: ir100.Times(16.5 / 31),
			end: january.End, newEnd: january.End,
		},
		{
			// Deleted on the 10th, 9 days in: the rest of its 90 days, 22/31
			// of January and all of February and March, is booked then.
			name:    "data deleted in the window is accrued, with its early deletion, and isn't existing",
			entries: []AccrualEntry{deleted},
			w:       january, at: projectedAt, upload: gatedUpload(std, 50*gib, 500), budget: 3.00,
			over:    [3]bool{false, false, false},
			accrued: ir100.Times(9.0 / 31).Plus(ir100.Times(2 + 22.0/31)), existing: none, existCom: none,
			newer: std50.Times(16.5 / 31), newCom: none,
			end: january.End, newEnd: january.End,
		},
		{
			name:    "an entry recorded after t, by a clock ahead, is existing, with its requests",
			entries: []AccrualEntry{ahead},
			w:       january, at: projectedAt, upload: gatedUpload(std, 50*gib, 500), budget: 3.00,
			over:    [3]bool{false, false, false},
			accrued: none, existing: std100.Times(16.0 / 31).Plus(ahead.OneTime), existCom: none,
			newer: std50.Times(16.5 / 31), newCom: none,
			end: january.End, newEnd: january.End,
		},
		{
			name:    "an upload of empty objects in STANDARD is only its requests",
			entries: nil,
			w:       january, at: projectedAt, upload: gatedUpload(std, 0, 2000), budget: 3.00,
			over:    [3]bool{false, false, false},
			accrued: none, existing: none, existCom: none,
			newer: none, newCom: none,
			end: january.End, newEnd: january.End,
		},
		{
			// Its 30 days run past the window, so it is committed to the end.
			name:    "an upload of empty objects in STANDARD_IA is billed its objects' 128 KB minimum",
			entries: nil,
			w:       january, at: projectedAt, upload: gatedUpload(config.StorageClassStandardIA, 0, 2000), budget: 3.00,
			over:    [3]bool{false, false, false},
			accrued: none, existing: none, existCom: none,
			newer: iaEmptyMonth.Times(16.5 / 31), newCom: iaEmptyMonth.Times(16.5 / 31),
			end: january.End, newEnd: january.End,
		},
		{
			name:    "an upload whose object count isn't known is priced as an entry's is",
			entries: nil,
			w:       january, at: projectedAt, upload: gatedUpload(std, 50*gib, 0), budget: 3.00,
			over:    [3]bool{false, false, false},
			accrued: none, existing: none, existCom: none,
			newer: monthOf(std, 50*gib, 0).Times(16.5 / 31), newCom: none,
			end: january.End, newEnd: january.End,
		},
		{
			name:    "a lifetime window projects existing data a month ahead, and the new upload its first month",
			entries: []AccrualEntry{testEntry("old", "p1", std, 100*gib, 1000, day(2026, 12, 1))},
			w:       lifetime, at: projectedAt, upload: gatedUpload(std, 50*gib, 500), budget: 6.00,
			over:    [3]bool{false, false, false},
			accrued: std100.Times(1 + 14.5/31), existing: std100, existCom: none,
			newer: std50, newCom: none,
			end: monthAfter(projectedAt), newEnd: monthAfter(projectedAt),
		},
		{
			// 15 January 2027 12:00 + 180 days is 14 July 12:00: 16.5/31 of
			// January, February to June, and 13.5/31 of July. The existing
			// entry's 180 days end on 9 July: 16.5/31 of January, February
			// to June, and 8/31 of July.
			name:    "a lifetime window projects a new DEEP_ARCHIVE upload, and existing data, to its 180 days",
			entries: []AccrualEntry{minEntry("deep", "p1", deep, 1024*gib, 1000, day(2027, 1, 10))},
			w:       lifetime, at: projectedAt, upload: gatedUpload(deep, 1024*gib, 1000), budget: 10,
			over:    [3]bool{false, false, false},
			accrued: deepTiB.Times(5.5 / 31), existing: deepTiB.Times(5 + 24.5/31), existCom: deepTiB.Times(5 + 24.5/31),
			newer: deepTiB.Times(5 + 30.0/31), newCom: deepTiB.Times(5 + 30.0/31),
			end: monthAfter(projectedAt), newEnd: time.Date(2027, 7, 14, 12, 0, 0, 0, time.UTC), existEnd: day(2027, 7, 9),
		},
		{
			// Its 90 days end on 1 April: 16.5/31 of January, February, and
			// March. A month ahead alone, existing data was under the
			// budget. The entry deleted on the 14th booked the rest of its
			// 90 days, to 12 April, then.
			name:    "a lifetime window projects existing GLACIER_IR to its 90 days, but not data already deleted",
			entries: []AccrualEntry{minEntry("ir", "p1", ir, 100*gib, 1000, day(2027, 1, 1)), deletedLater},
			w:       lifetime, at: projectedAt, upload: gatedUpload(std, 50*gib, 500), budget: 1.80,
			over:     [3]bool{false, true, true},
			accrued:  ir100.Times(14.5 / 31).Plus(ir100.Times(2.0 / 31)).Plus(ir100.Times(18.0/31 + 2 + 11.0/30)),
			existing: ir100.Times(2 + 16.5/31), existCom: ir100.Times(2 + 16.5/31),
			newer: std50, newCom: none,
			end: monthAfter(projectedAt), newEnd: monthAfter(projectedAt), existEnd: day(2027, 4, 1),
		},
		{
			// #1987 review, round 3, L3: at 1 March the month ahead ends on
			// 1 April at 00:00. Recorded 1 January at 01:00, its 90 days end
			// on 1 April at 01:00, an hour past it: kept that hour more.
			// Accrued: 30 days 23 hours of January's 31, and February;
			// existing: March, and an hour of April's 30 days.
			name:    "a lifetime window keeps existing data whose minimum ends an hour past the month ahead to its end",
			entries: []AccrualEntry{minEntry("ir", "p1", ir, 100*gib, 1000, time.Date(2027, 1, 1, 1, 0, 0, 0, time.UTC))},
			w:       lifetime, at: day(2027, 3, 1), upload: gatedUpload(std, 50*gib, 500), budget: 10,
			over:     [3]bool{false, false, false},
			accrued:  ir100.Times((30+23.0/24)/31 + 1),
			existing: ir100.Times(1 + 1.0/24/30), existCom: ir100.Times(1 + 1.0/24/30),
			newer: std50, newCom: none,
			end: day(2027, 4, 1), newEnd: day(2027, 4, 1), existEnd: time.Date(2027, 4, 1, 1, 0, 0, 0, time.UTC),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := AccrualLedger{Entries: tt.entries}
			p, err := l.ProjectWindow(tt.w, "p1", false, tt.at, tt.upload)
			require.NoError(t, err)

			assertAmount(t, tt.accrued.ListCost, tt.accrued.NetCost, p.Accrued, "accrued")
			assertAmount(t, tt.existing.ListCost, tt.existing.NetCost, p.Existing, "existing")
			assertAmount(t, tt.existCom.ListCost, tt.existCom.NetCost, p.ExistingCommitted, "existing, committed")
			assertAmount(t, tt.newer.ListCost, tt.newer.NetCost, p.New, "new")
			assertAmount(t, tt.newCom.ListCost, tt.newCom.NetCost, p.NewCommitted, "new, committed")
			assertAmount(t, oneTime.ListCost, oneTime.NetCost, p.NewOneTime, "new one-time")

			standing := tt.accrued.Plus(tt.existing)
			total := standing.Plus(tt.newer).Plus(oneTime)
			assertAmount(t, standing.ListCost, standing.NetCost, p.WithoutUpload(), "without the upload")
			assertAmount(t, total.ListCost, total.NetCost, p.Total(), "total")
			assert.Equal(t, tt.over, [3]bool{p.Accrued.NetCost > tt.budget, p.WithoutUpload().NetCost > tt.budget, p.Total().NetCost > tt.budget},
				"over the budget: accrued %.4f, without the upload %.4f, total %.4f", p.Accrued.NetCost, p.WithoutUpload().NetCost, p.Total().NetCost)

			assert.Equal(t, tt.w, p.Window)
			assert.True(t, p.At.Equal(tt.at), "at %s", p.At)
			assert.True(t, p.End.Equal(tt.end), "end %s, want %s", p.End, tt.end)
			assert.True(t, p.NewEnd.Equal(tt.newEnd), "new end %s, want %s", p.NewEnd, tt.newEnd)
			existEnd := tt.existEnd
			if existEnd.IsZero() {
				existEnd = tt.end
			}
			assert.True(t, p.ExistingEnd.Equal(existEnd), "existing end %s, want %s", p.ExistingEnd, existEnd)
		})
	}
}

// TestProjectWindow_AgreesWithTheAccrual: the new upload is projected as the
// entry its record makes accrues, in every class, for empty objects and
// small ones too. The per-object charges (a minimum billable object size,
// an archive class's overhead an object, Intelligent-Tiering's monitoring)
// are the accrual's, so what the gate projects for an upload is what the
// ledger then accrues for it (#1925 review).
func TestProjectWindow_AgreesWithTheAccrual(t *testing.T) {
	sizes := []struct {
		name           string
		bytes, objects int64
	}{
		{"empty objects", 0, 2000},
		{"1 KB objects", 2000 * 1024, 2000},
		{"200 KB objects", 2000 * 200 * 1024, 2000},
		{"large objects", 10 * gib, 100},
		{"objects not counted", 10 * gib, 0},
		{"nothing", 0, 0},
	}
	for _, w := range []Window{january, {Type: WindowLifetime}} {
		for _, class := range pricingfallback.Classes() {
			for _, s := range sizes {
				t.Run(fmt.Sprintf("%s/%s/%s", w.Type, class, s.name), func(t *testing.T) {
					u := gatedUpload(class, s.bytes, s.objects)
					p, err := AccrualLedger{}.ProjectWindow(w, "p1", false, projectedAt, u)
					require.NoError(t, err)

					r := CostRecord{Timestamp: projectedAt, StorageClass: string(class), SizeBytes: s.bytes, JobID: "up", ProjectID: "p1"}
					e := NewAccrualEntry(r, s.objects, u.Rate, u.OneTime, AccrualFromRecord)
					require.NoError(t, e.Validate())
					got := AccrualLedger{Entries: []AccrualEntry{e}}.ProjectCost("p1", projectedAt, p.NewEnd)
					assertAmount(t, got.Storage.ListCost, got.Storage.NetCost, p.New, "storage")
					assertAmount(t, got.Requests.ListCost, got.Requests.NetCost, p.NewOneTime, "requests")
				})
			}
		}
	}
}

// TestProjectWindow_Scope: a project's projection counts its own entries
// and digest, the global one every project's, and an entry id the ledger
// holds twice once (live).
func TestProjectWindow_Scope(t *testing.T) {
	std, ir := config.StorageClassStandard, config.StorageClassGlacierIR
	std100, ir50 := monthOf(std, 100*gib, 1000), monthOf(ir, 50*gib, 500)
	settled := pricelist.NewAmount(0.10, 0.08)

	own := testEntry("own", "p1", std, 100*gib, 1000, day(2026, 12, 1))
	// p2's entry started 1 November; November is in its digest. Its 90 days
	// end on 30 January, 14.5 days after t.
	other := minEntry("other", "p2", ir, 50*gib, 500, day(2026, 11, 1))
	other.AccrueFrom = day(2026, 12, 1)
	l := AccrualLedger{
		Entries: []AccrualEntry{own, other, own, other},
		Digests: map[string]AccrualDigest{"p2": {SettledThrough: day(2026, 12, 1), Days: map[string]AccrualCost{"2026-11-20": {Storage: settled}}}},
	}
	upload := gatedUpload(std, gib, 10)
	w := Window{Type: WindowLifetime}

	tests := []struct {
		name                        string
		project                     string
		global                      bool
		accrued, existing, existCom pricelist.Amount
	}{
		{"its own project", "p1", false, std100.Times(1 + 14.5/31), std100, pricelist.Amount{}},
		{"another project", "p2", false, settled.Plus(ir50.Times(1 + 14.5/31)), ir50, ir50.Times(14.5 / 31)},
		{"every project, for the global budget", "", true,
			std100.Times(1 + 14.5/31).Plus(settled).Plus(ir50.Times(1 + 14.5/31)), std100.Plus(ir50), ir50.Times(14.5 / 31)},
		{"a project with nothing", "p3", false, pricelist.Amount{}, pricelist.Amount{}, pricelist.Amount{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := l.ProjectWindow(w, tt.project, tt.global, projectedAt, upload)
			require.NoError(t, err)
			assertAmount(t, tt.accrued.ListCost, tt.accrued.NetCost, p.Accrued, "accrued")
			assertAmount(t, tt.existing.ListCost, tt.existing.NetCost, p.Existing, "existing")
			assertAmount(t, tt.existCom.ListCost, tt.existCom.NetCost, p.ExistingCommitted, "existing, committed")
		})
	}
}

// TestProjectWindow_Refuses: a window that is empty, isn't known, or
// doesn't hold t, and an upload in a class or at a price CargoShip can't
// price, or of a negative size, can't be projected. A time outside the
// window is ErrOutsideWindow, for the gate to tell apart.
func TestProjectWindow_Refuses(t *testing.T) {
	l := AccrualLedger{Entries: []AccrualEntry{testEntry("old", "p1", config.StorageClassStandard, gib, 10, day(2027, 1, 1))}}
	fixed := func(start, end time.Time) Window { return Window{Type: WindowFixed, Start: start, End: end} }
	tests := []struct {
		name    string
		w       Window
		at      time.Time
		upload  func(*NewUpload)
		want    string
		outside bool
	}{
		{name: "an empty window", w: fixed(day(2027, 1, 10), day(2027, 1, 10)), at: day(2027, 1, 10), want: "is empty"},
		{name: "a window that ends before it starts", w: fixed(day(2027, 1, 10), day(2027, 1, 5)), at: day(2027, 1, 7), want: "is empty"},
		{name: "a window with an end but no start", w: fixed(time.Time{}, day(2027, 2, 1)), at: projectedAt, want: "no start"},
		{name: "a monthly window with no end", w: Window{Type: WindowMonthly, Start: day(2027, 1, 1)}, at: projectedAt, want: "no end"},
		{name: "a lifetime window with an end", w: Window{Type: WindowLifetime, End: day(2027, 2, 1)}, at: projectedAt, want: "a lifetime window has no bounds"},
		{name: "a lifetime window with a start", w: Window{Type: WindowLifetime, Start: day(2027, 1, 1)}, at: projectedAt, want: "a lifetime window has no bounds"},
		{name: "a window that isn't known", w: Window{Type: WindowUnknown}, at: projectedAt, want: "isn't known"},
		{name: "a time before the window", w: january, at: january.Start.Add(-time.Nanosecond), want: "outside", outside: true},
		{name: "the window's end", w: january, at: january.End, want: "outside", outside: true},
		{name: "a time after the window", w: january, at: day(2027, 3, 1), want: "outside", outside: true},
		{name: "a fixed window that has ended", w: fixed(day(2026, 7, 1), day(2027, 1, 1)), at: projectedAt, want: "outside", outside: true},
		{name: "no time", w: january, at: time.Time{}, want: "no time"},
		{name: "a storage class CargoShip doesn't price", w: january, at: projectedAt,
			upload: func(u *NewUpload) { u.Class = "TAPE" }, want: `storage class "TAPE" isn't one CargoShip prices`},
		{name: "no storage price", w: january, at: projectedAt,
			upload: func(u *NewUpload) { u.Rate.List = 0 }, want: "no storage rate"},
		{name: "a negative price", w: january, at: projectedAt,
			upload: func(u *NewUpload) { u.Rate.Net = -0.01 }, want: "isn't a price"},
		{name: "a price that isn't a number", w: january, at: projectedAt,
			upload: func(u *NewUpload) { u.Rate.List = math.NaN() }, want: "isn't a price"},
		{name: "no STANDARD price for DEEP_ARCHIVE's 8 KB an object", w: january, at: projectedAt,
			upload: func(u *NewUpload) {
				u.Class, u.Rate = config.StorageClassDeepArchive, tableRate(config.StorageClassDeepArchive, 0.8)
				u.Rate.StandardList = 0
			}, want: "standard_list"},
		{name: "no monitoring price for INTELLIGENT_TIERING", w: january, at: projectedAt,
			upload: func(u *NewUpload) {
				u.Class, u.Rate = config.StorageClassIntelligentTiering, tableRate(config.StorageClassIntelligentTiering, 0.8)
				u.Rate.MonitoringList = 0
			}, want: "monitoring_list"},
		{name: "requests that aren't a cost", w: january, at: projectedAt,
			upload: func(u *NewUpload) { u.OneTime = pricelist.NewAmount(-0.05, -0.04) }, want: "one-time cost"},
		{name: "a negative size", w: january, at: projectedAt,
			upload: func(u *NewUpload) { u.Bytes = -1 }, want: "negative size"},
		{name: "a negative object count", w: january, at: projectedAt,
			upload: func(u *NewUpload) { u.Objects = -1 }, want: "negative size"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := gatedUpload(config.StorageClassStandard, gib, 10)
			if tt.upload != nil {
				tt.upload(&u)
			}
			p, err := l.ProjectWindow(tt.w, "p1", false, tt.at, u)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
			assert.Equal(t, tt.outside, errors.Is(err, ErrOutsideWindow), "ErrOutsideWindow: %v", err)
			assert.Equal(t, Projection{}, p)
		})
	}
}

// TestMonthAfter: a lifetime window's horizon is one month of storage as
// S3 bills it, whatever the month's length or where in it t is, so a new
// upload's projection there is the old "first month" exactly (P3).
func TestMonthAfter(t *testing.T) {
	pst := time.FixedZone("PST", -8*3600)
	tests := []struct {
		name string
		at   time.Time
		want time.Time // zero: only its length is checked
	}{
		{name: "a month's start", at: day(2027, 3, 1), want: day(2027, 4, 1)},
		{name: "February's start", at: day(2027, 2, 1), want: day(2027, 3, 1)},
		{name: "mid-January", at: projectedAt},
		{name: "31 January, into a short February", at: time.Date(2027, 1, 31, 12, 0, 0, 0, time.UTC)},
		{name: "a leap day", at: time.Date(2028, 2, 29, 6, 0, 0, 0, time.UTC)},
		{name: "December into January", at: time.Date(2027, 12, 20, 18, 30, 0, 0, time.UTC)},
		{name: "a time in another zone", at: time.Date(2027, 1, 31, 20, 0, 0, 0, pst)},
		{name: "a month's last instant", at: day(2027, 5, 1).Add(-time.Nanosecond)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := monthAfter(tt.at)
			assert.Equal(t, time.UTC, got.Location())
			m := storageMonths(tt.at, got)
			// A month to within float rounding: storageMonths can come out a
			// part in 10^16 short of it (#1925 review N1).
			assert.InDelta(t, 1.0, m, 1e-12, "a month: %s to %s is %v", tt.at.UTC(), got, m)
			if !tt.want.IsZero() {
				assert.True(t, got.Equal(tt.want), "%s, want %s", got, tt.want)
			}
		})
	}
}

// TestProjectWindow_InUTC: a projection is at the time it was asked for, in
// UTC, and a time outside the window is named in UTC, whatever zone it was
// given in (#1925 review N2).
func TestProjectWindow_InUTC(t *testing.T) {
	pst := time.FixedZone("PST", -8*3600)
	l := AccrualLedger{Entries: []AccrualEntry{testEntry("old", "p1", config.StorageClassStandard, gib, 10, day(2027, 1, 1))}}
	u := gatedUpload(config.StorageClassStandard, gib, 10)

	p, err := l.ProjectWindow(january, "p1", false, projectedAt.In(pst), u)
	require.NoError(t, err)
	assert.Equal(t, time.UTC, p.At.Location())
	assert.True(t, p.At.Equal(projectedAt), "%s", p.At)

	// 31 January at 20:00 PST is 1 February at 04:00 UTC, after January.
	_, err = l.ProjectWindow(january, "p1", false, time.Date(2027, 1, 31, 20, 0, 0, 0, pst), u)
	require.ErrorIs(t, err, ErrOutsideWindow)
	assert.Contains(t, err.Error(), "2027-02-01T04:00:00Z is outside the budget window, 2027-01-01 to 2027-01-31 (monthly)")
}
