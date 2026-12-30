package cost

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// #2306: v0.53.0 added two optional fields to the accrual entries,
// small_objects (#2198) and resumed (#2199), but kept writing format 1.
// v0.52.x reads a format-1 document, and a save of its rewrites the document
// without either field, for good: v0.53.0 then bills those entries on their
// average object size, and a resumed upload's from its record, both erring
// low. A document that holds an entry it would bill low without them is
// format 2 now (AccrualEntry.format), which v0.52.x refuses
// (errAccrualNewerFormat), so it fails closed instead.

// formatOf is the "format" of the accrual document data.
func formatOf(t *testing.T, data []byte) int {
	t.Helper()
	var probe struct {
		Format int `json:"format"`
	}
	require.NoError(t, json.Unmarshal(data, &probe))
	return probe.Format
}

// formatLedger is a ledger of three projects, each in a shard of its own: an
// entry that records its small objects (alpha's, #2198), a resumed upload's
// entry (beta's, #2199), and one with neither (delta's).
func formatLedger(t *testing.T) AccrualLedger {
	t.Helper()
	start := day(2027, 1, 1)
	small := smallEntry(config.StorageClassStandardIA, append(sizesOf(40, 4<<10), sizesOf(4, 1<<20)...), start)
	small.ID, small.Project = "small", "alpha"
	resumed := resumedEntry(config.StorageClassStandardIA, gib, 10, gib/2, 5, start, start.Add(10*24*time.Hour))
	resumed.ID, resumed.Project = "resumed", "beta"
	plain := testEntry("plain", "delta", config.StorageClassStandard, gib, 1, start)
	shards := map[int]bool{accrualShard("alpha"): true, accrualShard("beta"): true, accrualShard("delta"): true}
	require.Len(t, shards, 3, "the test needs three shards")
	l := AccrualLedger{Entries: []AccrualEntry{small, resumed, plain}}
	require.NoError(t, l.Validate())
	return l
}

// asV053Wrote is data, an accrual document this build wrote, as v0.53.0
// wrote it: the same bytes, of format 1.
func asV053Wrote(data []byte) []byte {
	return bytes.Replace(data, []byte(`"format": 2,`), []byte(`"format": 1,`), 1)
}

// TestAccrualFormat_SmallObjectsOrResumedAreFormat2 pins #2306: a document
// that holds a STANDARD_IA entry's small objects, or a resumed upload's
// entry, is written in format 2, which v0.52.x and v0.53.0 refuse rather
// than erase them. One that holds neither stays format 1, which every
// release since v0.52.0 reads, as it loses nothing there: a local store's
// file, and an S3 store's meta.json and each shard, by what each holds.
func TestAccrualFormat_SmallObjectsOrResumedAreFormat2(t *testing.T) {
	l := formatLedger(t)

	t.Run("local", func(t *testing.T) {
		dir := t.TempDir()
		store := &localAccrualStore{budget: localStore{path: filepath.Join(dir, "budgets.json")}}
		file := filepath.Join(dir, "budgets.accrual.json")
		for _, tt := range []struct {
			name    string
			entries []AccrualEntry
			want    int
		}{
			{"small objects", l.Entries[:1], 2},
			{"resumed", l.Entries[1:2], 2},
			{"neither", l.Entries[2:], 1},
			{"all three", l.Entries, 2},
		} {
			require.NoError(t, store.saveAccrual(AccrualLedger{Entries: tt.entries}, ""), tt.name)
			data, err := os.ReadFile(file) //nolint:gosec // the test's own temp path
			require.NoError(t, err)
			assert.Equal(t, tt.want, formatOf(t, data), tt.name)
			got, err := store.loadAccrual()
			require.NoError(t, err, "%s: this build reads it", tt.name)
			sameLedger(t, AccrualLedger{Entries: tt.entries}, got.ledger, tt.name)
		}
	})

	t.Run("s3", func(t *testing.T) {
		f := newFakeS3()
		store := newTestS3Store(f).accrualStore().(*s3AccrualStore)
		r, err := store.loadAccrual()
		require.NoError(t, err)
		require.NoError(t, store.saveAccrual(l, r.token))
		for key, want := range map[string]int{
			store.metaKey():                       1,
			store.shardKey(accrualShard("alpha")): 2,
			store.shardKey(accrualShard("beta")):  2,
			store.shardKey(accrualShard("delta")): 1,
		} {
			require.Contains(t, f.objects, key)
			assert.Equal(t, want, formatOf(t, f.objects[key]), key)
		}
		got, err := store.loadAccrual()
		require.NoError(t, err, "this build reads both formats")
		sameLedger(t, l, got.ledger, "round trip")
	})
}

// TestAccrualFormat_ReadsWhatV053WroteAndProtectsIt: a document v0.53.0
// wrote, of format 1 with either field, is read with both kept, and this
// build's next save writes it again as format 2, though nothing else in it
// changed, so a v0.52.x save can no longer erase what it holds (#2306).
func TestAccrualFormat_ReadsWhatV053WroteAndProtectsIt(t *testing.T) {
	l := formatLedger(t)

	t.Run("local", func(t *testing.T) {
		data, err := encodeDoc(accrualDoc{Entries: l.Entries})
		require.NoError(t, err)
		dir := t.TempDir()
		store := &localAccrualStore{budget: localStore{path: filepath.Join(dir, "budgets.json")}}
		file := filepath.Join(dir, "budgets.accrual.json")
		require.NoError(t, os.WriteFile(file, asV053Wrote(data), 0o600))
		got, err := store.loadAccrual()
		require.NoError(t, err)
		sameLedger(t, l, got.ledger, "v0.53.0's file")
		require.NoError(t, store.saveAccrual(got.ledger, got.token))
		after, err := os.ReadFile(file) //nolint:gosec // the test's own temp path
		require.NoError(t, err)
		assert.Equal(t, 2, formatOf(t, after), "written again as format 2")
	})

	t.Run("s3", func(t *testing.T) {
		f := newFakeS3()
		store := newTestS3Store(f).accrualStore().(*s3AccrualStore)
		r, err := store.loadAccrual()
		require.NoError(t, err)
		require.NoError(t, store.saveAccrual(l, r.token))
		was := map[string][]byte{}
		for key, data := range f.objects {
			was[key] = asV053Wrote(data)
			f.objects[key] = was[key]
		}

		store = newTestS3Store(f).accrualStore().(*s3AccrualStore)
		got, err := store.loadAccrual()
		require.NoError(t, err)
		sameLedger(t, l, got.ledger, "v0.53.0's shards")
		require.NoError(t, store.saveAccrual(got.ledger, got.token))
		for key, want := range map[string]int{
			store.metaKey():                       1,
			store.shardKey(accrualShard("alpha")): 2,
			store.shardKey(accrualShard("beta")):  2,
			store.shardKey(accrualShard("delta")): 1,
		} {
			assert.Equal(t, want, formatOf(t, f.objects[key]), key)
			assert.Equal(t, want == 1, bytes.Equal(was[key], f.objects[key]), "%s: only a shard that holds either field is written again", key)
		}
	})
}

// TestAccrualFormat_OnlyWhatAnOlderBuildWouldBillLow pins the review of
// #2306's fix: an entry makes its document format 2 only where a build of
// format 1, dropping Resumed and Small, would bill it low (AccrualEntry.format).
// sync records an empty Small for every upload, and most uploads are
// STANDARD's, so counting any Small turned nearly every ledger to format 2
// and locked v0.52.x and v0.53.0 agents out of it for no bill's sake.
func TestAccrualFormat_OnlyWhatAnOlderBuildWouldBillLow(t *testing.T) {
	start := day(2027, 1, 1)
	mixed := append(sizesOf(40, 4<<10), sizesOf(4, 1<<20)...)
	large := sizesOf(10, 1<<20)
	entry := func(class config.StorageClass, sizes []int64, small *pricingfallback.SmallObjects) AccrualEntry {
		e := minEntry("e", "p", class, sumOf(sizes), int64(len(sizes)), start)
		e.Small = small
		return e
	}
	of := func(sizes []int64) *pricingfallback.SmallObjects {
		s := pricingfallback.SmallObjectsOf(sizes...)
		return &s
	}
	resumed := resumedEntry(config.StorageClassStandard, gib, 10, gib/2, 5, start, start.Add(10*24*time.Hour))
	// An adoption a reconcile opened at its snapshot and dated before it
	// from its LastModified, #3011's review, round 2.
	adopted := entry(config.StorageClassStandard, large, nil)
	adopted.Origin = AccrualReconciled
	adopted.Resumed = &AccrualResumed{At: start.Add(10 * 24 * time.Hour), StoredBytes: adopted.PricedBytes(), Objects: adopted.Objects}
	for _, tt := range []struct {
		name string
		e    AccrualEntry
		want int
	}{
		{"neither field", entry(config.StorageClassStandardIA, mixed, nil), 1},
		{"STANDARD, with small objects", entry(config.StorageClassStandard, mixed, of(mixed)), 1},
		{"a sync's empty Small, STANDARD", entry(config.StorageClassStandard, large, &pricingfallback.SmallObjects{}), 1},
		{"INTELLIGENT_TIERING, with small objects", entry(config.StorageClassIntelligentTiering, mixed, of(mixed)), 1},
		{"GLACIER, with small objects", entry(config.StorageClassGlacier, mixed, of(mixed)), 1},
		{"DEEP_ARCHIVE, with small objects", entry(config.StorageClassDeepArchive, mixed, of(mixed)), 1},
		{"STANDARD_IA, with a small object", entry(config.StorageClassStandardIA, mixed, of(mixed)), 2},
		{"ONEZONE_IA, with a small object", entry(config.StorageClassOneZoneIA, mixed, of(mixed)), 2},
		{"GLACIER_IR, with a small object", entry(config.StorageClassGlacierIR, mixed, of(mixed)), 2},
		// Not the review's format 1: see TestAccrualFormat_Format1BillsNoLower's
		// listing that found more objects.
		{"STANDARD_IA, with no small objects", entry(config.StorageClassStandardIA, large, of(large)), 2},
		{"resumed", resumed, 2},
		{"reconciled, opened after its start", adopted, 3},
	} {
		require.NoError(t, tt.e.Validate(), tt.name)
		assert.Equal(t, tt.want, tt.e.format(), tt.name)
		data, err := encodeAccrualDoc([]AccrualEntry{tt.e}, nil)
		require.NoError(t, err)
		assert.Equal(t, tt.want, formatOf(t, data), "%s: the document", tt.name)
	}
}

// TestAccrualFormat_Format1BillsNoLower checks AccrualEntry.format against
// the pricing it stands on: an entry it leaves in format 1 costs no less,
// in any window, without its Small, which a build of format 1 drops. Each
// class, with small objects and without, whole, after a delete of part of
// it, and after a listing that found more objects than it records. The one
// case that bills lower without Small is the reason a Small with no small
// objects still makes a STANDARD_IA, ONEZONE_IA or GLACIER_IR entry format
// 2: there, each object the listing found beyond the entry's count is billed
// at the 128 KB minimum with Small (SmallObjects.Bound), and at the average
// size without it.
func TestAccrualFormat_Format1BillsNoLower(t *testing.T) {
	start := day(2027, 1, 1)
	at := start.Add(20 * 24 * time.Hour)
	windows := [][2]time.Time{{start, at}, {at, start.AddDate(0, 2, 0)}, {start, start.AddDate(0, 7, 0)}}
	total := func(e AccrualEntry, w [2]time.Time) float64 {
		c := e.Cost(w[0], w[1]).Total()
		return c.ListCost + c.NetCost
	}
	lowerWithout := map[string]bool{}
	for _, class := range []config.StorageClass{
		config.StorageClassStandard, config.StorageClassIntelligentTiering, config.StorageClassStandardIA,
		config.StorageClassOneZoneIA, config.StorageClassGlacierIR, config.StorageClassGlacier, config.StorageClassDeepArchive,
	} {
		for name, sizes := range map[string][]int64{
			"small objects":    append(sizesOf(40, 4<<10), sizesOf(4, 1<<20)...),
			"no small objects": sizesOf(10, 1<<20),
		} {
			n, b := int64(len(sizes)), sumOf(sizes)
			for scenario, closes := range map[string][]AccrualClose{
				"whole": nil,
				"part deleted": {{ID: "c", At: at, Reason: CloseDelete, StoredBytes: b / 2, Objects: n / 2,
					RemainingBytes: b - b/2, RemainingObjects: n - n/2}},
				"more objects listed": {{ID: "c", At: at, Reason: CloseReconcile, RemainingBytes: b, RemainingObjects: 2 * n}},
			} {
				e := minEntry("e", "p", class, b, n, start)
				s := pricingfallback.SmallObjectsOf(sizes...)
				e.Small, e.Closes = &s, closes
				require.NoError(t, e.Validate())
				dropped := e
				dropped.Small = nil
				for _, w := range windows {
					with, without := total(e, w), total(dropped, w)
					if without < with-1e-15 {
						lowerWithout[string(class)+", "+name+", "+scenario] = true
						assert.Equal(t, 2, e.format(), "%s, %s, %s: billed lower without Small, %g < %g, so format 2", class, name, scenario, without, with)
					}
				}
			}
		}
	}
	for _, class := range []config.StorageClass{config.StorageClassStandardIA, config.StorageClassOneZoneIA, config.StorageClassGlacierIR} {
		assert.True(t, lowerWithout[string(class)+", no small objects, more objects listed"],
			"%s: a listing that found more objects bills them at the minimum only with Small, so an empty Small is format 2", class)
	}
}

// accrualJSONFields is every JSON field of t and of each struct type its
// fields hold, as type.field, walking pointers, slices and maps. A type that
// marshals itself (time.Time) is a value, not walked.
func accrualJSONFields(t reflect.Type, seen map[reflect.Type]bool, out map[string]bool) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	marshaler := reflect.TypeFor[json.Marshaler]()
	if t.Kind() != reflect.Struct || seen[t] || t.Implements(marshaler) || reflect.PointerTo(t).Implements(marshaler) {
		return
	}
	seen[t] = true
	for f := range t.Fields() {
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		switch {
		case name == "-":
			continue
		case name == "" && f.Anonymous:
			accrualJSONFields(f.Type, seen, out)
			continue
		case name == "":
			name = f.Name
		}
		out[t.Name()+"."+name] = true
		accrualJSONFields(f.Type, seen, out)
	}
}

// TestAccrualFormat_EveryFieldHasAFormatDecision guards against #2306 again:
// v0.53.0 added two fields to the entries without a format decision, and a
// v0.52.x save erased them. Each field an accrual document can hold, at any
// depth, is listed here. A field added to any of these types fails this test
// until someone decides what a build that doesn't know it does with it. A
// build of format 1 drops it when it rewrites the document. If it would then
// bill an entry low, or misread the document, bump the format for the
// documents that hold it (AccrualEntry.format, docFormat, accrualFormat),
// and add a compat case (tests/compat, ledgerReleases); then add it here.
func TestAccrualFormat_EveryFieldHasAFormatDecision(t *testing.T) {
	got := map[string]bool{}
	accrualJSONFields(reflect.TypeFor[accrualDoc](), map[reflect.Type]bool{}, got)
	want := map[string]bool{}
	for _, f := range strings.Fields(accrualDocFields) {
		want[f] = true
	}
	for _, f := range slices.Sorted(maps.Keys(got)) {
		assert.True(t, want[f], "accrual document field %s has no format decision: see this test's comment, docFormat and #2306", f)
	}
	for _, f := range slices.Sorted(maps.Keys(want)) {
		assert.True(t, got[f], "field %s is listed, but no accrual document holds it: remove it from the list", f)
	}
}

// accrualDocFields is every field an accrual document holds, each with its
// format decision made: the fields of format 1, and format 2's (#2306),
// AccrualEntry.resumed, small_objects and theirs. AccrualClose.duplicate
// (#2480) stays format 1: a build that drops it books the early deletion a
// close of a count made twice doesn't owe, which bills high, never low.
// AccrualDigest.recorded and AccrualRecorded's (#2587) stay format 1: a
// build that drops them bills nothing differently, and budget reconcile
// then lists the upload's rooted roots again, and holds its entry under a
// denial, which errs high, never closes it (TestAccrualDoc_RecordedStaysFormat1).
// AccrualResumed.earlier and AccrualEarlier's (#3011) need no format of
// their own: only an entry with Resumed, format 2, holds them, and a build
// that drops them books Resumed's size, the whole upload's, from Start,
// which bills high, never low (TestAccrualFormat_EarlierBillsNoLowerWithout).
// AccrualResumed on an entry reconcile opened (#3011's review, round 2) is
// format 3: a build of format 2 refuses it as a part no record resumed, and
// one that dropped it would read the entry as opened at its start, older
// than it is, and close it from a listing or a deletion made before it was
// opened, which bills low. AccrualHand.continues_listed (#3088's review,
// round 7) is format 3: a build of format 2 drops it, and reads the
// continuation as one of an upload's own entry, which it closes on a
// deletion dated before the listing that opened the entry it continues,
// which bills low.
// AccrualEntry.store_at (#3044 review, round 3) stays format 1: a build
// that drops it bills nothing differently, and the gate then judges whether
// the record settles a reservation by its host's clock, with a day's slack,
// which settles fewer, and later, erring high, never low.
const accrualDocFields = `
accrualDoc.closing accrualDoc.digests accrualDoc.entries accrualDoc.format
accrualDoc.global_period accrualDoc.mirror_of accrualDoc.reattributing
accrualDoc.sightings
AccrualEntry.accrue_from AccrualEntry.chunks AccrualEntry.class
AccrualEntry.closes AccrualEntry.hand AccrualEntry.id AccrualEntry.left
AccrualEntry.location AccrualEntry.min_days AccrualEntry.objects
AccrualEntry.one_time AccrualEntry.origin AccrualEntry.project
AccrualEntry.provisional AccrualEntry.rate AccrualEntry.raw_bytes
AccrualEntry.recorded_class AccrualEntry.region AccrualEntry.repricings
AccrualEntry.resumed AccrualEntry.small_objects AccrualEntry.start
AccrualEntry.store_at AccrualEntry.stored_bytes AccrualEntry.upload_id
AccrualClose.at AccrualClose.by AccrualClose.duplicate AccrualClose.hand
AccrualClose.id AccrualClose.objects AccrualClose.raw AccrualClose.reason
AccrualClose.remaining_bytes AccrualClose.remaining_objects
AccrualClose.settled AccrualClose.settled_from AccrualClose.stored_bytes
AccrualClose.whole
AccrualClosing.at AccrualClosing.close AccrualClosing.entry
AccrualClosing.project
AccrualCost.early_deletion AccrualCost.requests AccrualCost.storage
AccrualDigest.carried AccrualDigest.carried_peak AccrualDigest.days
AccrualDigest.dropped AccrualDigest.recorded AccrualDigest.settled_through
AccrualDropped.id AccrualDropped.origin AccrualDropped.raw_bytes
AccrualDropped.start
AccrualHand.at AccrualHand.continues_listed AccrualHand.entry
AccrualHand.from AccrualHand.note AccrualHand.op
AccrualProvisional.recorded_list
AccrualRate.discounts AccrualRate.list AccrualRate.monitoring_list
AccrualRate.monitoring_net AccrualRate.net AccrualRate.priced_at
AccrualRate.source AccrualRate.standard_list AccrualRate.standard_net
AccrualRate.verified_on
AccrualReattributing.continuation AccrualReattributing.entry
AccrualReattributing.from AccrualReattributing.project
AccrualReattributing.to
AccrualRecorded.location AccrualRecorded.upload_id
AccrualRepricing.at AccrualRepricing.id AccrualRepricing.rate
AccrualResumed.at AccrualResumed.earlier AccrualResumed.objects
AccrualResumed.stored_bytes
AccrualEarlier.objects AccrualEarlier.stored_bytes AccrualEarlier.until
AccrualSeen.bytes AccrualSeen.first AccrualSeen.last AccrualSeen.records
AccrualSighting.at AccrualSighting.class AccrualSighting.location
AccrualSighting.upload_id
Amount.list_cost Amount.net_cost Amount.savings
BudgetPeriod.alert_threshold BudgetPeriod.enable_rollover
BudgetPeriod.end_date BudgetPeriod.fiscal_year_start_month
BudgetPeriod.grant_name BudgetPeriod.max_budget BudgetPeriod.max_volume_gb
BudgetPeriod.start_date BudgetPeriod.type
BudgetPeriod.volume_alert_threshold
ChunkRange.from ChunkRange.to
SmallObjects.bytes SmallObjects.objects
`
