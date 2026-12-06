package cost

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// gibRecords is a record of 1 GiB in project p for each name, a day apart
// from 1 January 2026, by name.
func gibRecords(names ...string) map[string]CostRecord {
	out := make(map[string]CostRecord, len(names))
	for i, n := range names {
		out[n] = legacyRecord(n, "p", "STANDARD", gib, day(2026, 1, 1+i))
	}
	return out
}

// legacyOf is a legacy ledger of rs, with carried totals for p folded from
// carried.
func legacyOf(rs []CostRecord, carried ...CostRecord) LedgerState {
	st := LedgerState{Records: rs}
	if len(carried) > 0 {
		c := CarriedTotals{First: carried[0].Timestamp, Last: carried[0].Timestamp}
		for _, r := range carried {
			c.Records++
			c.SizeBytes += r.SizeBytes
			c.First = minTime(c.First, r.Timestamp)
			c.Last = maxTime(c.Last, r.Timestamp)
		}
		st.Carried = map[string]CarriedTotals{"p": c}
	}
	return st
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// pick is rs's records by name, in order.
func pick(rs map[string]CostRecord, names ...string) []CostRecord {
	out := make([]CostRecord, len(names))
	for i, n := range names {
		out[i] = rs[n]
	}
	return out
}

// TestAdoptLegacy_ARecordBroughtBack: v0.14.0 saves the snapshot it loaded
// with a fresh token (saveState), so a save of its brings back records
// another binary trimmed since, drops the records added since, and drops the
// carried totals. A record brought back that is trimmed again is counted
// once: by its entry, whether or not a save saw it back, and when v0.14.0's
// own cap dropped the oldest of its snapshot, so the totals start again later
// (the #1768 review, round 2: 6 GiB against 5).
func TestAdoptLegacy_ARecordBroughtBack(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	rs := gibRecords("a", "b", "c", "d", "e", "f", "g")
	for _, tt := range []struct {
		name  string
		steps []LedgerState
		want  int64
	}{
		{"seen back", []LedgerState{
			legacyOf(pick(rs, "a", "b", "c")),
			legacyOf(pick(rs, "b", "c", "d"), rs["a"]),
			legacyOf(pick(rs, "a", "b", "c", "e")), // v0.14.0: a back, d dropped
			legacyOf(pick(rs, "b", "c", "e"), rs["a"]),
		}, 5 * gib},
		{"its cap dropped the oldest, trimmed again unseen", []LedgerState{
			legacyOf(pick(rs, "a", "b", "c", "d")),
			legacyOf(pick(rs, "c", "d", "e"), rs["a"], rs["b"]),
			// v0.14.0's save (b back, its cap dropping a; e dropped), then a
			// trim of b again, with no save between.
			legacyOf(pick(rs, "c", "d", "f", "g"), rs["b"]),
		}, 7 * gib},
		{"its cap dropped the oldest, seen back", []LedgerState{
			legacyOf(pick(rs, "a", "b", "c", "d")),
			legacyOf(pick(rs, "c", "d", "e"), rs["a"], rs["b"]),
			legacyOf(pick(rs, "b", "c", "d", "f")),
			legacyOf(pick(rs, "c", "d", "f", "g"), rs["b"]),
		}, 7 * gib},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := adoptSteps(AccrualLedger{}, p, tt.steps...)
			require.NoError(t, got.Validate())
			assert.Equal(t, tt.want, representedBytes(got, "p"), "each record once")
			last := tt.steps[len(tt.steps)-1]
			assert.Equal(t, got, adoptSteps(got, p, last), "adopting again adopts nothing")
		})
	}
}

// TestAdoptLegacy_ABackupRestored: a backup of the store restored over it
// brings back records trimmed since, with the carried totals as they were:
// fewer, from the same first record. That is the totals rolled back, not
// started again, so nothing they carried is counted again, then or as the
// records brought back are trimmed again; records carried beyond the most
// they held are (the #1768 review, round 2: 7 GiB against 4).
func TestAdoptLegacy_ABackupRestored(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	rs := gibRecords("a", "b", "c", "d", "e", "f", "g", "h", "i")
	backup := legacyOf(pick(rs, "b", "c", "d"), rs["a"])
	before := []LedgerState{
		legacyOf(pick(rs, "a", "b", "c")),
		backup,
		legacyOf(pick(rs, "d", "e", "f"), rs["a"], rs["b"], rs["c"]),
	}
	// x was recorded and trimmed with no save of this build between: no
	// entry stands for it.
	x := legacyRecord("x", "p", "STANDARD", gib, day(2026, 1, 4).Add(12*time.Hour))
	for _, tt := range []struct {
		name  string
		steps []LedgerState
		want  int64
	}{
		{"seen", []LedgerState{backup, legacyOf(pick(rs, "c", "d", "g"), rs["a"], rs["b"])}, 7 * gib},
		{"not seen", []LedgerState{legacyOf(pick(rs, "c", "d", "g"), rs["a"], rs["b"])}, 7 * gib},
		{"carried beyond the most they held", []LedgerState{
			backup,
			legacyOf(pick(rs, "c", "d", "g"), rs["a"], rs["b"]),
			legacyOf(pick(rs, "g", "h", "i"), rs["a"], rs["b"], rs["c"], rs["d"], x),
		}, 10 * gib},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := adoptSteps(AccrualLedger{}, p, append(before[:len(before):len(before)], tt.steps...)...)
			require.NoError(t, got.Validate())
			assert.Equal(t, tt.want, representedBytes(got, "p"), "each record once")
			last := tt.steps[len(tt.steps)-1]
			assert.Equal(t, got, adoptSteps(got, p, last), "adopting again adopts nothing")
		})
	}
}

// TestAdoptLegacy_KeepsTheRecurringRate: a record this build recorded in
// us-west-2, adopted as if a release had written it, against the entry
// recorded with it. What the record cost beyond what the table prices it at
// is requests for objects beyond the count adoption assumes, which a small
// chunk size makes many: its first month books it, and it isn't charged
// again in every later month at a scaled-up storage rate (the #1768 review,
// round 2: ×1.19 to ×5.88 over a year).
func TestAdoptLegacy_KeepsTheRecurringRate(t *testing.T) {
	for _, tt := range []struct {
		class   config.StorageClass
		objects int64
	}{
		{config.StorageClassStandard, 1000},
		{config.StorageClassGlacier, 1000},
		{config.StorageClassDeepArchive, 100},
		{config.StorageClassDeepArchive, 1000},
	} {
		t.Run(fmt.Sprintf("%s/%d", tt.class, tt.objects), func(t *testing.T) {
			store, sibling := localTestStore(t)
			m := testManager(t, store, nil)
			usage := []ClassUsage{{StorageClass: tt.class, SizeBytes: gib, Objects: tt.objects}}
			require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up", usage, "us-west-2", "up", "p", nil))
			records := m.reporter.SnapshotRecords()
			require.Len(t, records, 1)
			own := entriesByID(t, AccrualLedger{Entries: readAccrualDoc(t, sibling).Entries})[AccrualID(records[0])]
			require.Equal(t, AccrualFromRecord, own.Origin)

			got, _ := adoptLegacy(AccrualLedger{}, LedgerState{Records: records}, accrualPricer{contract: pricelist.NewContract(nil)}, adoptNow)
			require.Len(t, got.Entries, 1)
			adopted := got.Entries[0]
			year := func(e AccrualEntry) float64 { return e.Cost(e.Start, e.Start.AddDate(1, 0, 0)).Total().ListCost }
			ratio := year(adopted) / year(own)
			t.Logf("a year: adopted %.6f, from the record %.6f (×%.3f)", year(adopted), year(own), ratio)

			assert.InDelta(t, records[0].Amount().ListCost, firstMonthList(adopted), 1e-12, "its first month books what the record cost")
			assert.InDelta(t, own.Rate.List, adopted.Rate.List, 1e-15, "the storage rate the record was priced at, not scaled up")
			assert.LessOrEqual(t, ratio, 1+1e-9, "no more than the entry recorded with it")
			assert.GreaterOrEqual(t, ratio, 0.95, "the archive overhead of the objects beyond the assumed count is booked in the first month only")
		})
	}
}

// TestAdoptLegacy_WhenTheTotalsStartAgain: the carried totals started again
// count every record they carry as new: totals whose first record is later
// than any the totals held (a wipe no save saw, then a trim that carries
// more than the totals held before), and totals after a wipe a save saw,
// wherever their first record falls (a record of a writer whose clock is
// behind). Every record no entry stands for gets a carried entry.
func TestAdoptLegacy_WhenTheTotalsStartAgain(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	migrated, _ := adoptLegacy(AccrualLedger{}, LedgerState{Carried: map[string]CarriedTotals{
		"p": {Records: 2, SizeBytes: 20 * gib, First: day(2026, 1, 1), Last: day(2026, 1, 2)},
	}}, p, adoptNow)
	require.Equal(t, 20*gib, representedBytes(migrated, "p"))
	for _, tt := range []struct {
		name  string
		steps []LedgerState
		want  int64
	}{
		{"a later first record, carrying more", []LedgerState{{Carried: map[string]CarriedTotals{
			"p": {Records: 3, SizeBytes: 30 * gib, First: day(2026, 3, 1), Last: day(2026, 3, 3)},
		}}}, 50 * gib},
		{"after a wipe a save saw", []LedgerState{{}, {Carried: map[string]CarriedTotals{
			"p": {Records: 1, SizeBytes: 5 * gib, First: day(2026, 1, 1), Last: day(2026, 1, 1)},
		}}}, 25 * gib},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := adoptSteps(migrated, p, tt.steps...)
			require.NoError(t, got.Validate())
			assert.Equal(t, tt.want, representedBytes(got, "p"))
		})
	}
}

// TestAdoptLegacy_MoreLeaversThanCarried: of the records that left, the
// oldest are the ones a trim carried, as many as it carried; the rest are
// marked as gone, and every one still stands for its record.
func TestAdoptLegacy_MoreLeaversThanCarried(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	rs := gibRecords("x1", "x2", "x3", "y")
	withAll := adoptSteps(AccrualLedger{}, p, legacyOf(pick(rs, "x1", "x2", "x3", "y")))
	// Two of the three were trimmed into totals that span all three; an old
	// binary dropped the other.
	got := adoptSteps(withAll, p, legacyOf(pick(rs, "y"), rs["x1"], rs["x3"]))
	require.NoError(t, got.Validate())
	byID := entriesByID(t, got)
	assert.Equal(t, AccrualLeftCarried, byID[AccrualID(rs["x1"])].Left)
	assert.Equal(t, AccrualLeftCarried, byID[AccrualID(rs["x2"])].Left)
	assert.Equal(t, AccrualLeftGone, byID[AccrualID(rs["x3"])].Left)
	assert.Equal(t, 4*gib, representedBytes(got, "p"), "no carried entry: each record once")
}

// TestCarriedEntry_ID: a carried entry's id is its project's and the totals
// it was made between: the totals before, the most they held, and now, each
// by its count, bytes and first and last records. Totals that differ in any
// make another entry; the same ones, the same.
func TestCarriedEntry_ID(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	c := CarriedTotals{Records: 2, SizeBytes: 2 * gib, First: day(2026, 1, 1), Last: day(2026, 1, 2)}
	seen := seenOf(c)
	prev := AccrualSeen{Records: 1, Bytes: gib, First: day(2026, 1, 1), Last: day(2026, 1, 1)}
	r := recordCount{records: 1, bytes: gib}
	id := func(project string, prev, peak, seen AccrualSeen) string {
		return p.carriedEntry(project, c, prev, peak, seen, r, 1, adoptNow).ID
	}
	base := id("p", prev, prev, seen)
	assert.Equal(t, base, id("p", prev, prev, seen), "the same totals, the same entry")
	other := func(s AccrualSeen, f func(*AccrualSeen)) AccrualSeen {
		f(&s)
		return s
	}
	for name, got := range map[string]string{
		"another project":    id("q", prev, prev, seen),
		"totals before":      id("p", AccrualSeen{}, prev, seen),
		"the most held":      id("p", prev, seen, seen),
		"bytes now":          id("p", prev, prev, other(seen, func(s *AccrualSeen) { s.Bytes++ })),
		"first record now":   id("p", prev, prev, other(seen, func(s *AccrualSeen) { s.First = s.First.Add(-time.Hour) })),
		"last record now":    id("p", prev, prev, other(seen, func(s *AccrualSeen) { s.Last = s.Last.Add(time.Hour) })),
		"bytes before":       id("p", other(prev, func(s *AccrualSeen) { s.Bytes++ }), prev, seen),
		"last record before": id("p", other(prev, func(s *AccrualSeen) { s.Last = s.Last.Add(time.Hour) }), prev, seen),
	} {
		assert.NotEqual(t, base, got, name)
	}
}
