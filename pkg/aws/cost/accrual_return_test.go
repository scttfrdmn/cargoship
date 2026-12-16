package cost

import (
	"context"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/pricing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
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

// regionalPricingClient is a Price List that lists storage prices (USD a
// GB-month) by region and volume type, and no other product. Like the SDK's
// client, it fails once its context has ended.
type regionalPricingClient map[string]map[string]string

func (c regionalPricingClient) GetProducts(ctx context.Context, in *pricing.GetProductsInput, _ ...func(*pricing.Options)) (*pricing.GetProductsOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("operation error Pricing: GetProducts: %w", err)
	}
	volume := filterValue(in, "volumeType")
	out := &pricing.GetProductsOutput{}
	if usd, ok := c[filterValue(in, "regionCode")][volume]; ok {
		out.PriceList = []string{storageProduct(volume, usd)}
	}
	return out, nil
}

// filterValue is the value in's filter on field asks for, or "".
func filterValue(in *pricing.GetProductsInput, field string) string {
	for _, f := range in.Filters {
		if aws.ToString(f.Field) == field {
			return aws.ToString(f.Value)
		}
	}
	return ""
}

// TestAdoptLegacy_KeepsTheRecurringRate: a record this build recorded, its
// storage priced from the Price List, adopted as if a release had written
// it, against the entry recorded with it: in us-west-2, priced as the table
// is, and in sa-east-1, dearer, with that entry in the ledger as evidence.
//   - Where the Price List prices the record's region and class at adoption,
//     the entry accrues at its rate. What the record cost beyond what that
//     prices its first month is requests for objects beyond the count
//     adoption assumes, which a small chunk size makes many: its first month
//     books it, and it isn't charged again in every later month at a
//     scaled-up storage rate (the #1768 review, round 2: ×1.19 to ×5.88 over
//     a year).
//   - Where it doesn't, the evidence prices its storage, as the Price List
//     would: never below it, however small a part of the record's cost its
//     requests were (the #1768 review, round 5: capped at the record's cost,
//     sa-east-1 GLACIER and DEEP_ARCHIVE accrued ×0.62 to ×0.92 with their
//     price in the ledger), and never above it, however large (#2266: scaled
//     up to the record's cost, a record charged at Deep Archive's staging
//     rate accrued ×21 its rate every month). Its first month books the rest,
//     as it does where the Price List answers, and the overhead's STANDARD
//     price, of which there is no evidence, is scaled up to the record's
//     cost, as far as its ceiling, which errs high (round 3).
//   - The evidence is left out of a price the Price List gives: an entry
//     priced ×50 leaves the rate the Price List's (round 5).
func TestAdoptLegacy_KeepsTheRecurringRate(t *testing.T) {
	t.Cleanup(pricingfallback.SetWarningOutput(io.Discard))
	listed := regionalPricingClient{
		"us-west-2": {"Standard": "0.023", "Amazon Glacier": "0.0036", "Glacier Deep Archive": "0.00099"},
		"sa-east-1": {"Standard": "0.0405", "Amazon Glacier": "0.00765", "Glacier Deep Archive": "0.0032"},
	}
	for _, region := range []string{"us-west-2", "sa-east-1"} {
		for _, tt := range []struct {
			class   config.StorageClass
			size    int64
			objects int64
		}{
			{config.StorageClassStandard, gib, 1000},
			{config.StorageClassGlacier, gib, 1000},
			{config.StorageClassDeepArchive, gib, 100},
			{config.StorageClassDeepArchive, gib, 1000},
			// The default chunking (64 MiB parts: 1600 objects for 100 GiB),
			// and the objects adoption assumes (AssumedObjects: 1024), where
			// requests are a small part of the cost. Fewer objects than it
			// assumes err high, by the requests and overhead it assumes.
			{config.StorageClassGlacier, 100 * gib, 1600},
			{config.StorageClassDeepArchive, 100 * gib, 1600},
			{config.StorageClassDeepArchive, 100 * gib, 1024},
		} {
			t.Run(fmt.Sprintf("%s/%s/%dGiB/%d", region, tt.class, tt.size/gib, tt.objects), func(t *testing.T) {
				store, sibling := localTestStore(t)
				m := testManager(t, store, nil)
				m.pricingMgr.config.UseAWSPricingAPI, m.pricingMgr.pricingAPI = true, listed
				usage := []ClassUsage{{StorageClass: tt.class, SizeBytes: tt.size, Objects: tt.objects}}
				require.NoError(t, m.RecordCompletedUploadByClass(context.Background(), "up", usage, region, "up", "p", nil))
				records := m.reporter.SnapshotRecords()
				require.Len(t, records, 1)
				own := entriesByID(t, AccrualLedger{Entries: readAccrualDoc(t, sibling).Entries})[AccrualID(records[0])]
				require.Equal(t, AccrualFromRecord, own.Origin)
				require.Equal(t, RateLive, own.Rate.Source, "the upload's storage priced from the Price List, or the test tests nothing")
				// The record, and the entry recorded with it, moved to
				// recordedAt2446, as if recorded then (#2446): recording dates
				// a record by the wall clock (recordArchivalCosts), and the
				// first month this checks is a month only where the two
				// calendar months it spans are as long.
				// Nothing else of a fresh entry is dated, to shift with it: a
				// field that is would skew its first month, so it fails here
				// first (the #2453 review).
				require.Empty(t, own.Closes, "a fresh entry has no closes")
				require.Empty(t, own.Repricings, "nor re-pricings")
				require.Nil(t, own.Resumed, "nor a resume")
				require.Nil(t, own.Provisional, "nor is it provisional")
				by := recordedAt2446.Sub(records[0].Timestamp)
				records[0].Timestamp = recordedAt2446
				own.Start, own.AccrueFrom, own.Rate.PricedAt = own.Start.Add(by), own.AccrueFrom.Add(by), own.Rate.PricedAt.Add(by)
				require.WithinDuration(t, recordedAt2446, own.Start, 0, "the entry starts at its record")
				evidence := own
				evidence.ID, evidence.UploadID = "evidence", "evidence"
				year := func(e AccrualEntry) float64 { return e.Cost(e.Start, e.Start.AddDate(1, 0, 0)).Total().ListCost }
				adopt := func(p accrualPricer, evidence AccrualEntry) AccrualEntry {
					got, _ := adoptLegacy(AccrualLedger{Entries: []AccrualEntry{evidence}}, LedgerState{Records: records}, p, adoptNow)
					e := entriesByID(t, got)[AccrualID(records[0])]
					require.Equal(t, AccrualAdopted, e.Origin)
					assert.GreaterOrEqual(t, firstMonthList(e), records[0].Amount().ListCost-1e-12, "its first month books what the record cost at least")
					return e
				}
				live := accrualPricer{contract: m.pricingMgr.contract, live: m.accrual.lookup.at(context.Background())}

				t.Run("the Price List answers", func(t *testing.T) {
					adopted := adopt(live, evidence)
					ratio := year(adopted) / year(own)
					t.Logf("a year: adopted %.6f, from the record %.6f (×%.3f)", year(adopted), year(own), ratio)
					assert.Equal(t, RateLive, adopted.Rate.Source)
					assert.InDelta(t, records[0].Amount().ListCost, firstMonthList(adopted), 1e-12, "its first month books what the record cost")
					assert.InDelta(t, own.Rate.List, adopted.Rate.List, 1e-15, "the storage rate the record was priced at, not scaled up")
					assert.InDelta(t, own.Rate.StandardList, adopted.Rate.StandardList, 1e-15, "and the overhead's")
					assert.LessOrEqual(t, ratio, 1+1e-9, "no more than the entry recorded with it")
					assert.GreaterOrEqual(t, ratio, 0.94, "the archive overhead of the objects beyond the assumed count is booked in the first month only")
				})
				t.Run("the Price List answers, and an entry priced ×50", func(t *testing.T) {
					bogus := evidence
					bogus.Rate.List = 50 * pricingfallback.StoragePrice(tt.class)
					adopted := adopt(live, bogus)
					assert.Equal(t, own.Rate.List, adopted.Rate.List, "the Price List's price, exactly")
					assert.Equal(t, own.Rate.StandardList, adopted.Rate.StandardList)
					assert.Equal(t, RateLive, adopted.Rate.Source)
					assert.LessOrEqual(t, year(adopted)/year(own), 1+1e-9)
				})
				t.Run("it doesn't", func(t *testing.T) {
					adopted := adopt(accrualPricer{contract: m.pricingMgr.contract}, evidence)
					ratio := year(adopted) / year(own)
					t.Logf("a year: adopted %.6f, from the record %.6f (×%.3f)", year(adopted), year(own), ratio)
					source := RateTable // us-west-2's prices are the table's: a record that cost no more is priced so
					if adopted.Rate.List > pricingfallback.StoragePrice(tt.class) {
						source = RateRegional
					}
					assert.Equal(t, source, adopted.Rate.Source)
					assert.Equal(t, region == "sa-east-1", source == RateRegional, "sa-east-1's price above the table's, and us-west-2's the table's")
					assert.InDelta(t, own.Rate.List, adopted.Rate.List, 1e-15, "the evidence's storage rate: the region's price")
					assert.GreaterOrEqual(t, year(adopted), year(adopt(live, evidence))-1e-12, "no less than where the Price List answers")
					assert.GreaterOrEqual(t, ratio, 0.94, "the archive overhead of the objects beyond the assumed count is booked in the first month only")
				})
			})
		}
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
		return p.carriedEntry(project, c, prev, peak, seen, r, adoptNow).ID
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

// TestAdoptLegacy_GrowthAfterARollback: a backup restored over the store
// rolls the carried totals back, and adoption sees it. Records trimmed after
// the backup was taken, and before it was restored, are in the most the
// totals held, and neither back nor carried. Old binaries then trim records
// they recorded (no entry stands for them), with no save of this build
// between, into totals no larger than the most they held. Every one of those
// is counted: a slot of the most the totals held whose record isn't back is
// one carried since, not one counted already (the #1768 review, round 3: 8
// GiB against 9, and 7 against 9 with two slots vacated).
func TestAdoptLegacy_GrowthAfterARollback(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	rs := gibRecords("a", "b", "c", "d", "e", "f", "g", "h", "n1", "n2", "n3")
	backup := legacyOf(pick(rs, "b", "c", "d"), rs["a"])
	for _, tt := range []struct {
		name  string
		steps []LedgerState
		want  int64
	}{
		{"one slot vacated", []LedgerState{
			legacyOf(pick(rs, "a", "b", "c")),
			backup,
			legacyOf(pick(rs, "b", "c", "d", "e"), rs["a"]),
			legacyOf(pick(rs, "f", "g", "h"), pick(rs, "a", "b", "c", "d", "e")...),
			backup,
			legacyOf(pick(rs, "n2", "n3"), pick(rs, "a", "b", "c", "d", "n1")...),
		}, 11 * gib},
		{"two slots vacated", []LedgerState{
			legacyOf(pick(rs, "a", "b", "c")),
			backup,
			legacyOf(pick(rs, "b", "c", "d", "e", "f"), rs["a"]),
			legacyOf(pick(rs, "g", "h"), pick(rs, "a", "b", "c", "d", "e", "f")...),
			backup,
			legacyOf(pick(rs, "n3"), pick(rs, "a", "b", "c", "d", "n1", "n2")...),
		}, 11 * gib},
		// n1 has an entry, which fills the slot: no carried entry counts it
		// again.
		{"a slot filled by a record with an entry", []LedgerState{
			legacyOf(pick(rs, "a", "b", "c")),
			backup,
			legacyOf(pick(rs, "b", "c", "d", "e"), rs["a"]),
			legacyOf(pick(rs, "f", "g", "h"), pick(rs, "a", "b", "c", "d", "e")...),
			backup,
			legacyOf(pick(rs, "b", "c", "d", "n1"), rs["a"]),
			legacyOf(pick(rs, "n2", "n3"), pick(rs, "a", "b", "c", "d", "n1")...),
		}, 11 * gib},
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

// TestAdoptLegacy_AnUnsavedEntryAfterARollback: this process recorded b,
// and its entry's save failed. Before any adoption saw b, it was trimmed, so
// another writer's adoption counted it with a carried entry. A backup restored
// since rolled the totals back to before b. This process's next save leaves
// its entry for b out: b's record isn't back, and the most the totals held
// carried it, so the carried entry stands for it.
func TestAdoptLegacy_AnUnsavedEntryAfterARollback(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	rs := gibRecords("a", "x", "b", "c")
	backup := legacyOf(pick(rs, "x"), rs["a"])
	fresh := adoptSteps(AccrualLedger{}, p,
		legacyOf(pick(rs, "a", "x")),
		backup,
		legacyOf(pick(rs, "c"), rs["a"], rs["x"], rs["b"]),
		backup,
	)
	require.Equal(t, 4*gib, representedBytes(fresh, "p"), "b by a carried entry")
	own := testEntry(AccrualID(rs["b"]), "p", config.StorageClassStandard, gib, 1, rs["b"].Timestamp)
	l, err := applyOwnEntries(fresh, []AccrualEntry{own}, backup)
	require.NoError(t, err)
	l, _ = adoptLegacy(l, backup, p, adoptNow)
	assert.Equal(t, 4*gib, representedBytes(l, "p"), "b once")
}

// TestAdoptLegacy_RecordsOfOneTime: two records of one time, one trimmed
// into the totals and the other not yet. When the other is trimmed, it is
// beyond the most the totals held, though the totals' span (one instant)
// could have carried it before: its entry stands for it, and no carried entry
// counts it again (the #1768 review, round 3: 4 GiB against 3).
func TestAdoptLegacy_RecordsOfOneTime(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	at := day(2026, 1, 1)
	x, y := legacyRecord("x", "p", "STANDARD", gib, at), legacyRecord("y", "p", "STANDARD", gib, at)
	z := legacyRecord("z", "p", "STANDARD", gib, at.AddDate(0, 0, 1))
	got := adoptSteps(AccrualLedger{}, p,
		legacyOf([]CostRecord{x, y, z}),
		legacyOf([]CostRecord{y, z}, x),
		legacyOf([]CostRecord{z}, x, y),
	)
	require.NoError(t, got.Validate())
	assert.Equal(t, 3*gib, representedBytes(got, "p"), "each record once")
	assert.Equal(t, AccrualLeftCarried, entriesByID(t, got)[AccrualID(y)].Left)
}

// TestAdoptLegacy_ABackupOfAnotherLineage: a backup of the store from
// before the carried totals started again (a release before v0.47.0 wiped
// them), restored and seen. Its totals' first record is earlier than the
// totals it replaces: a rollback, not a new start. The records brought back
// are trimmed again into totals that hold more than the most they held, and
// the one trimmed is counted once, by its entry (the #1768 review, round 3:
// 7 GiB against 6).
func TestAdoptLegacy_ABackupOfAnotherLineage(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	rs := gibRecords("a", "b", "c", "d", "e", "f")
	backup := legacyOf(pick(rs, "b", "c"), rs["a"])
	got := adoptSteps(AccrualLedger{}, p,
		legacyOf(pick(rs, "a", "b", "c")),
		backup,
		legacyOf(pick(rs, "c", "d")),          // v0.44.0: the totals wiped, b dropped
		legacyOf(pick(rs, "d", "e"), rs["c"]), // v0.51.1: c trimmed, the totals started again
		backup,                                // restored
		legacyOf(pick(rs, "c", "f"), rs["a"], rs["b"]), // b trimmed again
	)
	require.NoError(t, got.Validate())
	assert.Equal(t, 6*gib, representedBytes(got, "p"), "each record once")
	assert.Equal(t, AccrualLeftCarried, entriesByID(t, got)[AccrualID(rs["b"])].Left)
}

// TestAdoptLegacy_ARecordBackIsALeaverAgain: a record that left uncarried
// (v0.44.0 dropped it) and came back is a leaver again when it next leaves:
// trimmed into totals, its entry stands for it, and no carried entry counts
// it again.
func TestAdoptLegacy_ARecordBackIsALeaverAgain(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	rs := gibRecords("a", "b", "c")
	got := adoptSteps(AccrualLedger{}, p,
		legacyOf(pick(rs, "a", "b", "c")),
		legacyOf(pick(rs, "b", "c")), // v0.44.0 dropped a
		legacyOf(pick(rs, "a", "b", "c")),
		legacyOf(pick(rs, "b", "c"), rs["a"]),
	)
	require.NoError(t, got.Validate())
	assert.Equal(t, 3*gib, representedBytes(got, "p"), "each record once")
	assert.Equal(t, AccrualLeftCarried, entriesByID(t, got)[AccrualID(rs["a"])].Left)
}

// TestAdoptLegacy_CarriedAgainAfterARollback: after a rollback, the records
// carried again, up to the most the totals held, are the records carried
// since less those carried beyond it. Oldest first, as many leavers as were
// carried again are marked as carried, and the rest as gone; one carried
// beyond is counted by its entry, and no carried entry counts a leaver again.
func TestAdoptLegacy_CarriedAgainAfterARollback(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	rs := gibRecords("a", "b", "c", "d", "x", "y")
	rolledBack := adoptSteps(AccrualLedger{}, p,
		legacyOf(pick(rs, "a", "b", "c", "d")),
		legacyOf(pick(rs, "x"), pick(rs, "a", "b", "c", "d")...),
		legacyOf(pick(rs, "b", "c", "d"), rs["a"]), // a backup restored
	)
	require.Equal(t, 5*gib, representedBytes(rolledBack, "p"))

	t.Run("more leavers than carried again", func(t *testing.T) {
		// Two carried since, all within the most the totals held, and three
		// leavers they span: b and c are carried again, d left uncarried.
		got := adoptSteps(rolledBack, p, legacyOf(pick(rs, "y"), rs["a"], rs["b"], rs["x"]))
		require.NoError(t, got.Validate())
		byID := entriesByID(t, got)
		assert.Equal(t, AccrualLeftCarried, byID[AccrualID(rs["b"])].Left)
		assert.Equal(t, AccrualLeftCarried, byID[AccrualID(rs["c"])].Left)
		assert.Equal(t, AccrualLeftGone, byID[AccrualID(rs["d"])].Left)
		assert.Equal(t, 6*gib, representedBytes(got, "p"), "each record once")
	})
	t.Run("and beyond the most they held", func(t *testing.T) {
		// b, c and d carried again, and y beyond: four carried since, one of
		// them beyond the four the totals held.
		got := adoptSteps(rolledBack, p,
			legacyOf(pick(rs, "b", "c", "d", "y"), rs["a"]),
			legacyOf(nil, pick(rs, "a", "b", "c", "d", "y")...))
		require.NoError(t, got.Validate())
		assert.Equal(t, 6*gib, representedBytes(got, "p"), "each record once")
		for _, n := range []string{"b", "c", "d", "y"} {
			assert.Equal(t, AccrualLeftCarried, entriesByID(t, got)[AccrualID(rs[n])].Left, n)
		}
	})
}

// TestAdoptLegacy_ALeaverOfAProjectWithNoTotals: a project with no carried
// totals and no digest whose record leaves (a release before v0.47.0 drops
// it) has the record's entry marked as gone.
func TestAdoptLegacy_ALeaverOfAProjectWithNoTotals(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	rs := gibRecords("a", "b")
	got := adoptSteps(AccrualLedger{}, p, legacyOf(pick(rs, "a", "b")), legacyOf(pick(rs, "b")))
	require.NoError(t, got.Validate())
	assert.Empty(t, got.Digests, "no totals, no digest")
	assert.Equal(t, AccrualLeftGone, entriesByID(t, got)[AccrualID(rs["a"])].Left)
}

// TestAdoptLegacy_GrowthAfterAnUnseenRestore documents a known limit, which
// errs low (the #1768 review, round 4): a restore no save saw, then trims no
// save saw. The restore takes the carried totals below those adoption last
// saw, and old binaries' trims bring them back up to no more than that, so
// adoption finds nothing carried since. A record trimmed into a slot of the
// totals that a record not brought back left vacant is lost, when no entry
// stands for it. A save that sees the restore counts it (the "seen" cases,
// and TestAdoptLegacy_GrowthAfterARollback).
func TestAdoptLegacy_GrowthAfterAnUnseenRestore(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	rs := gibRecords("a", "b", "c", "d", "e", "f", "g", "h", "n1", "n2", "n3", "n4")
	backup := legacyOf(pick(rs, "b", "c", "d"), rs["a"])
	oneSlot := []LedgerState{
		legacyOf(pick(rs, "a", "b", "c")),
		backup,
		legacyOf(pick(rs, "b", "c", "d", "e"), rs["a"]),
		legacyOf(pick(rs, "f", "g", "h"), pick(rs, "a", "b", "c", "d", "e")...), // e vacates a slot when the backup is restored
	}
	twoSlots := []LedgerState{
		legacyOf(pick(rs, "a", "b", "c")),
		backup,
		legacyOf(pick(rs, "b", "c", "d", "e", "f"), rs["a"]),
		legacyOf(pick(rs, "g", "h"), pick(rs, "a", "b", "c", "d", "e", "f")...),
	}
	// A second restore: a later backup, restored and seen, then the first,
	// restored and not seen.
	later := legacyOf(pick(rs, "d", "e"), rs["a"], rs["b"], rs["c"])
	twoRestores := []LedgerState{
		legacyOf(pick(rs, "a", "b", "c", "d")),
		backup,
		legacyOf(pick(rs, "c", "d"), rs["a"], rs["b"]),
		later,
		legacyOf(pick(rs, "f", "g"), pick(rs, "a", "b", "c", "d", "e")...),
		later, // restored, and seen
	}
	steps := func(before []LedgerState, after ...LedgerState) []LedgerState {
		return append(before[:len(before):len(before)], after...)
	}
	for _, tt := range []struct {
		name        string
		steps       []LedgerState
		want, truth int64
	}{
		{"one slot, the restore seen", steps(oneSlot, backup, legacyOf(pick(rs, "n2", "n3"), pick(rs, "a", "b", "c", "d", "n1")...)), 11 * gib, 11 * gib},
		{"one slot, the restore unseen", steps(oneSlot, legacyOf(pick(rs, "n2", "n3"), pick(rs, "a", "b", "c", "d", "n1")...)), 10 * gib, 11 * gib},
		{"two slots, the restore unseen", steps(twoSlots, legacyOf(pick(rs, "n3"), pick(rs, "a", "b", "c", "d", "n1", "n2")...)), 9 * gib, 11 * gib},
		{"a second restore, seen", steps(twoRestores, backup, legacyOf(pick(rs, "n2", "n3", "n4"), pick(rs, "a", "b", "c", "d", "n1")...)), 11 * gib, 11 * gib},
		{"a second restore, unseen", steps(twoRestores, legacyOf(pick(rs, "n2", "n3", "n4"), pick(rs, "a", "b", "c", "d", "n1")...)), 10 * gib, 11 * gib},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := adoptSteps(AccrualLedger{}, p, tt.steps...)
			require.NoError(t, got.Validate())
			assert.Equal(t, tt.want, representedBytes(got, "p"), "today's figure, against %d GiB carried and kept", tt.truth/gib)
		})
	}
}

// TestLeftLedger_MatchesLeaversInOrder: after a rollback, the records
// carried since the totals were last seen are those carried again, up to the
// most the totals held, and those carried beyond it. Oldest first, a leaver
// the most they held spans is matched to one carried again, else to one
// carried beyond; one it doesn't span to one carried beyond, else to one
// carried again into a slot another record left vacant; and every other
// leaver is gone. The count matched is the same whatever the order: the
// order decides which kind's bytes a leaver is taken from, and so the
// carried entry's bytes, when a leaver is larger than what was carried of its
// kind. Each kind's bytes left are at least 0, so the entry errs high.
func TestLeftLedger_MatchesLeaversInOrder(t *testing.T) {
	p := accrualPricer{contract: pricelist.NewContract(nil)}
	d := func(n int) time.Time { return day(2026, 1, n) }
	// Carried since: 3 records of 5 GiB, beyond the most held 1 of 3 GiB,
	// so carried again 2 of 2 GiB.
	digest := AccrualDigest{
		Carried:     AccrualSeen{Records: 1, Bytes: gib, First: d(1), Last: d(1)},
		CarriedPeak: AccrualSeen{Records: 3, Bytes: 3 * gib, First: d(1), Last: d(3)},
	}
	seen := CarriedTotals{Records: 4, SizeBytes: 6 * gib, First: d(1), Last: d(5)}
	leaver := func(id string, bytes int64, at time.Time) AccrualEntry {
		return testEntry(id, "p", config.StorageClassStandard, bytes, 1, at)
	}
	for _, tt := range []struct {
		name     string
		leavers  []AccrualEntry
		gone     []string // the rest are carried
		residual recordCount
	}{
		{"a large one the most they held spans: carried again",
			[]AccrualEntry{leaver("x", 5*gib, d(2))}, nil, recordCount{records: 2, bytes: 3 * gib}},
		{"a large one it doesn't span: carried beyond",
			[]AccrualEntry{leaver("x", 5*gib, d(4))}, nil, recordCount{records: 2, bytes: 2 * gib}},
		{"more it spans than were carried again: beyond",
			[]AccrualEntry{leaver("x1", gib, d(2)), leaver("x2", gib, d(2).Add(time.Hour)), leaver("x3", gib, d(3)), leaver("x4", gib, d(4))},
			[]string{"x4"}, recordCount{}},
		{"more it doesn't span than were carried beyond: a vacant slot",
			[]AccrualEntry{leaver("y1", gib, d(4)), leaver("y2", gib, d(4).Add(time.Hour)), leaver("y3", gib, d(5)), leaver("y4", gib, d(5).Add(time.Hour))},
			[]string{"y4"}, recordCount{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := AccrualLedger{Entries: tt.leavers, Digests: map[string]AccrualDigest{"p": digest}}
			got := p.leftLedger(l.clone(), "p", seen, map[string]bool{}, adoptNow)
			var residual recordCount
			for _, e := range got.Entries {
				switch {
				case e.Origin == AccrualCarried:
					residual = recordCount{records: int(e.Objects), bytes: e.RawBytes}
				case slices.Contains(tt.gone, e.ID):
					assert.Equal(t, AccrualLeftGone, e.Left, e.ID)
				default:
					assert.Equal(t, AccrualLeftCarried, e.Left, e.ID)
				}
			}
			assert.Equal(t, tt.residual, residual, "the carried entry's records and bytes")
		})
	}
}

// TestAccrualSeen_Widen: the most of two sets of totals is the more records
// and bytes, the earlier first record and the later last, whichever holds
// each; totals of no record are none.
func TestAccrualSeen_Widen(t *testing.T) {
	a := AccrualSeen{Records: 3, Bytes: 3 * gib, First: day(2026, 1, 2), Last: day(2026, 1, 4)}
	b := AccrualSeen{Records: 2, Bytes: 5 * gib, First: day(2026, 1, 1), Last: day(2026, 1, 3)}
	want := AccrualSeen{Records: 3, Bytes: 5 * gib, First: day(2026, 1, 1), Last: day(2026, 1, 4)}
	assert.Equal(t, want, a.widen(b))
	assert.Equal(t, want, b.widen(a))
	assert.Equal(t, a, a.widen(AccrualSeen{}))
	assert.Equal(t, a, AccrualSeen{}.widen(a))
}
