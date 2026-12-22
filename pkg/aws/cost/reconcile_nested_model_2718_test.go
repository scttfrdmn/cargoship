package cost

import (
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// The #2718 review, round 3: a model of an upload, A, at modelOuter, and an
// upload stored inside A's root, B, at modelNested, over 80 days of random
// reconcile runs with --apply, each run's ledger the last one's. It checks
// what the ledger books for both against what S3 stores, in GB-months of
// storage and of early deletion (the rest of a minimum, as a charge books
// it), summed over classes:
//
//   - never below it;
//   - above it only by the documented allowances (modelAllowance): a
//     change counted from the snapshot of the first run that measures it
//     (a deletion, a transition, B's deletion), and B's objects counted in
//     A's entry from the run that counted them there, before B's entry was
//     recorded, to the run that cuts them, with that cut's early deletion,
//     booked once.
//
// What reconcile can't see before a listing finds it, it doesn't book:
// data an upload records is billed from its record's Start, and data it
// first learns of from a listing (a write outside CargoShip under A's root,
// what a lifecycle rule moved into a class, an adoption, from its first
// sighting) from the snapshot that first measures it, as the docs say
// (`resized`, `class_opened`, `adopted`). The model's truth counts them so.
//
// A run listing A's location counts what the cmd's lister does
// (listReconcileLocationCounting): B's objects are left out of A's, in
// Nested, once B's entry is open and the run has listed its location; while
// it isn't, they are A's; and where S3 denied the run that location, A is
// left unmeasured, with no data counted (TestBudgetReconcile_ADeniedNested
// LocationLeavesTheOuterUploadUnmeasured pins the cmd).
//
// A listing counts sizes, so it can't tell a deletion of A's own data from
// a write beside it of as much: a run between them sees nothing change,
// and books no early deletion for the deletion. That holds for any upload,
// nested or not, so the model keeps them apart: a forced run of every
// project, which S3 denies nothing, measures A between any two of A's
// changes (a deletion, a write, the lifecycle transition, B's first
// write). A's own deletions are of its first objects, and come before the
// transition; nothing written later, or moved to GLACIER_IR, is deleted, as
// a deletion of those, before their own minimum and after the entry's, is
// booked no early deletion (the minimum counts from the entry's record).
//
// CARGOSHIP_RECONCILE_MODEL_ITERATIONS runs that many histories, from
// CARGOSHIP_RECONCILE_MODEL_SEED (default 1); -short and the default run
// modelDefaultIterations, from seed 1.

const (
	modelOuter  = "s3://b/nest"
	modelNested = "s3://b/nest/uploads/A/nested"
	modelMiB    = 1 << 20
	// modelSkew bounds each uploader's clock against the store's and S3's:
	// twice the 15 minutes a reconcile waits after a record (MinAge).
	modelSkew              = 2 * DefaultReconcileMinAge
	modelDefaultIterations = 2000
)

// modelObject is one object of A's own data, or of B's.
type modelObject struct {
	bytes   int64
	written time.Time // its LastModified, by S3's clock
	gone    time.Time // when it was deleted; zero for never
	class   string    // its class when written
}

// modelRun is one reconcile run of the model, with --apply.
type modelRun struct {
	at      time.Time
	project string // "" for every project
	adopt   bool
	denied  string // the location S3 denies the run: "", modelNested or modelOuter
	forced  bool   // a run of every project that measures A between two of A's changes
}

// nestModel is one history of A and B.
type nestModel struct {
	seed      uint64
	t0, end   time.Time
	aRecorded bool          // A's upload recorded its entry; else a run with --adopt adopts it
	aRecord   time.Time     // when A's upload recorded it, by the store's clock
	skewA     time.Duration // A's uploader's clock, against the store's
	own       []modelObject // A's own data
	transfer  time.Time     // when a lifecycle rule moves A's own data to GLACIER_IR; zero for never
	bProject  string
	bWrite    time.Time // when B's upload stored its objects
	bRecord   time.Time // when it recorded its entry, by the store's clock
	skewB     time.Duration
	bGone     time.Time // when B was deleted, its manifest too; zero for never
	bObjects  []modelObject
	bManifest int64 // its manifest's size, under A's root too
	priceAt   time.Time
	priceK    float64
	runs      []modelRun
}

// modelIterations is how many histories the model runs, and the first seed.
func modelIterations(t *testing.T) (n int, first uint64) {
	t.Helper()
	n, first = modelDefaultIterations, 1
	if s := os.Getenv("CARGOSHIP_RECONCILE_MODEL_ITERATIONS"); s != "" {
		v, err := strconv.Atoi(s)
		require.NoError(t, err, "CARGOSHIP_RECONCILE_MODEL_ITERATIONS")
		n = v
	}
	if s := os.Getenv("CARGOSHIP_RECONCILE_MODEL_SEED"); s != "" {
		v, err := strconv.ParseUint(s, 10, 64)
		require.NoError(t, err, "CARGOSHIP_RECONCILE_MODEL_SEED")
		first = v
	}
	return n, first
}

// newNestModel makes the history of seed.
func newNestModel(seed uint64) *nestModel {
	r := rand.New(rand.NewPCG(seed, 2718))
	t0 := day(2027, 1, 1)
	m := &nestModel{seed: seed, t0: t0, end: t0.AddDate(0, 0, 80), bManifest: 20 << 10}
	skew := func() time.Duration { return time.Duration(r.Int64N(int64(2*modelSkew)+1)) - modelSkew }
	between := func(from, to time.Time) time.Time {
		if !to.After(from) {
			return from
		}
		return from.Add(time.Duration(r.Int64N(int64(to.Sub(from)))))
	}
	ia := string(config.StorageClassStandardIA)
	m.skewA, m.skewB = skew(), skew()
	m.aRecorded = r.Float64() < 0.7
	m.bProject = "p"
	if r.Float64() < 0.5 {
		m.bProject = "q"
	}
	for range 4 {
		m.own = append(m.own, modelObject{bytes: modelMiB, written: t0, class: ia})
	}
	m.aRecord = t0.Add(10 * time.Minute)
	writeB := func(at time.Time) {
		m.bWrite = at
		m.bRecord = at.Add(10*time.Minute + time.Duration(r.Int64N(int64(8*time.Hour))))
		for range 2 {
			m.bObjects = append(m.bObjects, modelObject{bytes: modelMiB, written: at, class: ia})
		}
		if r.Float64() < 0.4 {
			m.bGone = m.bRecord.Add(24*time.Hour + time.Duration(r.Int64N(int64(20*24*time.Hour))))
		}
	}
	changesFrom := t0.Add(time.Hour)
	kinds := []string{"b"}
	if !m.aRecorded {
		// A run that records A's first sighting, then one that adopts it.
		// B may store its objects before either: before the sighting, A's
		// entry is adopted from a time before B's were written.
		sighted := between(t0.Add(2*time.Hour), t0.Add(12*time.Hour))
		adopted := between(sighted.Add(4*time.Hour), sighted.Add(72*time.Hour))
		switch x := r.Float64(); {
		case x < 0.25:
			writeB(between(t0.Add(30*time.Minute), sighted.Add(-30*time.Minute)))
			kinds = nil
		case x < 0.5:
			writeB(between(sighted.Add(30*time.Minute), adopted.Add(-2*time.Hour)))
			kinds = nil
		}
		m.runs = append(m.runs, modelRun{at: sighted, project: "p", forced: true},
			modelRun{at: adopted, project: "p", adopt: true, forced: true})
		changesFrom = adopted.Add(time.Hour)
	}

	// A's changes, in a random order: B's first write, up to two deletions
	// of A's first objects, a write of A's own, and a transition, after the
	// deletions. A forced run measures A between each two.
	for range r.IntN(3) {
		kinds = append(kinds, "delete")
	}
	if r.Float64() < 0.5 {
		kinds = append(kinds, "write")
	}
	if r.Float64() < 0.4 {
		kinds = append(kinds, "transfer")
	}
	r.Shuffle(len(kinds), func(i, j int) { kinds[i], kinds[j] = kinds[j], kinds[i] })
	if slices.Contains(kinds, "transfer") {
		kinds = append(slices.DeleteFunc(kinds, func(k string) bool { return k == "transfer" }), "transfer")
	}
	at, prev := changesFrom, time.Time{}
	deleted := 0
	for _, k := range kinds {
		at = at.Add(6*time.Hour + time.Duration(r.Int64N(int64(9*24*time.Hour))))
		if !prev.IsZero() {
			m.runs = append(m.runs, modelRun{at: between(prev.Add(time.Hour), at.Add(-time.Hour)), forced: true})
		}
		switch k {
		case "b":
			writeB(at)
		case "delete":
			m.own[deleted].gone = at
			deleted++
		case "write":
			m.own = append(m.own, modelObject{bytes: modelMiB, written: at, class: ia})
		case "transfer":
			m.transfer = at
		}
		prev = at
	}
	if r.Float64() < 0.5 {
		m.priceAt, m.priceK = between(t0, m.end), []float64{0.8, 1.25}[r.IntN(2)]
	}
	// Random runs, two near B's record, none within 20 minutes before a
	// forced run, which would leave A recent then.
	forced := slices.Clone(m.runs)
	var times []time.Time
	for range 6 + r.IntN(9) {
		times = append(times, between(t0.Add(time.Hour), m.end.Add(-3*time.Hour)))
	}
	for range 2 {
		times = append(times, m.bRecord.Add(time.Duration(r.Int64N(int64(100*time.Minute)))-40*time.Minute))
	}
	for _, at := range times {
		if at.Before(t0.Add(time.Hour)) || slices.ContainsFunc(forced, func(f modelRun) bool {
			d := f.at.Sub(at)
			return d >= 0 && d < 20*time.Minute || d < 0 && d > -time.Minute
		}) {
			continue
		}
		run := modelRun{at: at}
		switch x := r.Float64(); {
		case x < 0.3:
		case x < 0.8:
			run.project = "p"
			run.adopt = r.Float64() < 0.3
			if m.bProject == "q" && r.Float64() < 0.5 {
				run.denied = modelNested
			}
		default:
			run.project = "q"
			if r.Float64() < 0.3 {
				run.denied = modelOuter
			}
		}
		m.runs = append(m.runs, run)
	}
	m.runs = append(m.runs, modelRun{at: m.end.Add(-2 * time.Hour), forced: true})
	slices.SortStableFunc(m.runs, func(a, b modelRun) int { return a.at.Compare(b.at) })
	return m
}

// stored reports whether o is stored at t.
func (o modelObject) stored(t time.Time) bool {
	return o.written.Before(t) && (o.gone.IsZero() || o.gone.After(t))
}

// first reports whether o is one of A's first objects, which A's upload
// stored.
func (m *nestModel) first(o modelObject) bool { return o.written.Equal(m.t0) }

// classAt is the class of A's own object o at t: a lifecycle rule moves A's
// first objects to GLACIER_IR at transfer.
func (m *nestModel) classAt(o modelObject, t time.Time) string {
	if m.first(o) && !m.transfer.IsZero() && m.transfer.Before(t) {
		return string(config.StorageClassGlacierIR)
	}
	return o.class
}

// bStored reports whether B's objects are stored at t.
func (m *nestModel) bStored(t time.Time) bool {
	return !m.bWrite.IsZero() && m.bWrite.Before(t) && (m.bGone.IsZero() || m.bGone.After(t))
}

// modelEntry is upload's entry as its upload records it, at location.
func modelEntry(id, project, location string, bytes, objects int64, start time.Time) AccrualEntry {
	ia := config.StorageClassStandardIA
	e := testEntry(id, project, ia, bytes, objects, start)
	e.UploadID, e.Location, e.StoredBytes, e.MinDays = id, location, bytes, pricingfallback.MinStorageDays(ia)
	return e
}

// openOf reports whether l has an open entry of upload at location.
func openOf(l AccrualLedger, upload, location string) bool {
	return slices.ContainsFunc(l.Entries, func(e AccrualEntry) bool {
		_, _, open := e.openSize()
		return open && e.UploadID == upload && e.Location == location
	})
}

// addTo counts an object of bytes written at written in class in u.
func addTo(u *ListedUpload, class string, bytes int64, written time.Time) {
	if u.Data == nil {
		u.Data = map[string]ListedClass{}
	}
	c := u.Data[class]
	if c.Objects == 0 || written.Before(c.Oldest) {
		c.Oldest = written
	}
	c.Newest = latest(c.Newest, written)
	c.Bytes += bytes
	c.Objects++
	u.Data[class] = c
	u.Newest = latest(u.Newest, written)
}

// listings is what run's listings find, as the cmd's lister counts them,
// with the locations S3 denied the run and those it is given. counted is
// whether A's listing counted B's objects in A's.
func (m *nestModel) listings(l AccrualLedger, run modelRun, countDenied bool) (ls []ReconcileListing, unlisted, given []string, counted bool) {
	t := run.at
	aOpen, bOpen := openOf(l, "A", modelOuter), openOf(l, "B", modelNested)
	if !aOpen {
		given = []string{modelOuter} // --location, to find A
	}
	nestedListed := bOpen && run.denied != modelNested
	if bOpen && !nestedListed {
		unlisted = append(unlisted, modelNested)
	}
	if aOpen && run.denied == modelOuter {
		unlisted = append(unlisted, modelOuter)
	} else {
		a := ListedUpload{Manifest: true, Newest: m.t0}
		for _, o := range m.own {
			if o.stored(t) {
				addTo(&a, m.classAt(o, t), o.bytes, o.written)
			}
		}
		std := string(config.StorageClassStandard)
		switch {
		case !m.bStored(t):
		case nestedListed:
			for _, o := range m.bObjects {
				a.Nested = append(a.Nested, ListedNested{Upload: "B", Location: modelNested, Class: o.class, Bytes: o.bytes})
			}
			a.Nested = append(a.Nested, ListedNested{Upload: "B", Location: modelNested, Class: std, Bytes: m.bManifest})
		case bOpen && !countDenied:
			a.Data = nil
			a.Unmeasured = fmt.Sprintf("S3 denied listing %q, where an upload stored inside its root is recorded", modelNested)
		default:
			for _, o := range m.bObjects {
				addTo(&a, o.class, o.bytes, o.written)
			}
			addTo(&a, std, m.bManifest, m.bWrite)
			counted = true
		}
		ls = append(ls, listingAt(modelOuter, map[string]ListedUpload{"A": a}))
	}
	if nestedListed {
		up := map[string]ListedUpload{}
		if m.bStored(t) {
			b := ListedUpload{Manifest: true}
			for _, o := range m.bObjects {
				addTo(&b, o.class, o.bytes, o.written)
			}
			up["B"] = b
		}
		ls = append(ls, listingAt(modelNested, up))
	}
	return ls, unlisted, given, counted
}

// reprice is the price list the runs re-price at: every price priceK times
// as much from priceAt.
func (m *nestModel) reprice(e *AccrualEntry, at time.Time) (AccrualRate, string) {
	if m.priceK == 0 || at.Before(m.priceAt) {
		return e.Rate, ""
	}
	return scaledRate(e.Rate, m.priceK, m.priceAt), ""
}

// modelSeen is what one run did of A and B.
type modelSeen struct {
	run       modelRun
	aMeasured bool // its listing of A counted A's data, and it reconciled A's entries, or adopted A
	bMeasured bool
	counted   bool // and that listing counted B's objects in A's
	adopted   bool
	codes     []string
}

// play runs m's history: each run's ledger is the last one's, with each
// upload's entry once it recorded it. countDenied counts B's objects in A's
// on a run S3 denied B's location, as the cmd's lister did before the #2718
// review, round 3.
func (m *nestModel) play(t *testing.T, countDenied bool) (AccrualLedger, []modelSeen) {
	t.Helper()
	var l AccrualLedger
	if m.aRecorded {
		l.Entries = append(l.Entries, modelEntry("A", "p", modelOuter, 4*modelMiB, 4, m.aRecord.Add(m.skewA)))
	}
	bAdded := false
	var seen []modelSeen
	for _, run := range m.runs {
		if !bAdded && !m.bRecord.IsZero() && m.bRecord.Before(run.at) {
			l.Entries = append(l.Entries, modelEntry("B", m.bProject, modelNested, 2*modelMiB, 2, m.bRecord.Add(m.skewB)))
			bAdded = true
		}
		aOpen, bOpen := openOf(l, "A", modelOuter), openOf(l, "B", modelNested)
		ls, unlisted, given, counted := m.listings(l, run, countDenied)
		req := ReconcileRequest{Project: run.project, At: run.at, MinAge: DefaultReconcileMinAge, Listings: ls, Unlisted: unlisted,
			Given: given, Adopt: run.adopt}
		out, rep, err := planReconcile(l, req, testOpen, m.reprice)
		require.NoError(t, err, "seed %d, run at %s", m.seed, run.at)
		require.NoError(t, out.Validate(), "seed %d, run at %s", m.seed, run.at)
		l = out
		s := modelSeen{run: run}
		skipped := func(upload string) bool {
			return slices.ContainsFunc(rep.Skipped, func(x ReconcileSkip) bool { return x.UploadID == upload })
		}
		s.adopted = slices.ContainsFunc(rep.Changes, func(c ReconcileChange) bool { return c.UploadID == "A" && c.Code == ReconcileAdopted })
		outerListed := !slices.Contains(unlisted, modelOuter)
		s.aMeasured = outerListed && (run.project == "" || run.project == "p") && (aOpen && !skipped("A") || s.adopted)
		s.bMeasured = slices.ContainsFunc(ls, func(x ReconcileListing) bool { return x.Location == modelNested }) &&
			(run.project == "" || run.project == m.bProject) && bOpen && !skipped("B")
		s.counted = counted && s.aMeasured
		for _, c := range rep.Changes {
			s.codes = append(s.codes, c.UploadID+":"+string(c.Code))
		}
		for _, x := range rep.Skipped {
			s.codes = append(s.codes, x.UploadID+":skip "+string(x.Code))
		}
		seen = append(seen, s)
	}
	return l, seen
}

// gibOf is bytes in GiB.
func gibOf(bytes int64) float64 { return float64(bytes) / (1 << 30) }

// booked is what l books to m.end, in GB-months: of storage, and of the
// rest of each minimum an early-deletion charge books.
func (m *nestModel) booked(l AccrualLedger) float64 {
	var total float64
	for i := range l.Entries {
		e := &l.Entries[i]
		spans, charges := e.timeline()
		for _, s := range spans {
			to := s.to
			if to.IsZero() || to.After(m.end) {
				to = m.end
			}
			if to.After(s.from) {
				total += gibOf(s.bytes) * storageMonths(s.from, to)
			}
		}
		for _, c := range charges {
			if r := e.rateAt(c.at); r.Net > 0 {
				total += c.amount.NetCost / r.Net
			}
		}
	}
	return total
}

// aEntry is A's first entry in STANDARD_IA, which stands for A's first
// objects: its upload's record, or its adoption.
func aEntry(l AccrualLedger) (AccrualEntry, bool) {
	var a AccrualEntry
	found := false
	for _, e := range l.Entries {
		if e.UploadID == "A" && e.listedClass() == string(config.StorageClassStandardIA) && (!found || e.Start.Before(a.Start)) {
			a, found = e, true
		}
	}
	return a, found
}

// measuredAfter is the first run of seen after at that measured A (b:
// B), and m.end where none did.
func (m *nestModel) measuredAfter(seen []modelSeen, at time.Time, b bool) time.Time {
	for _, s := range seen {
		if s.run.at.After(at) && (!b && s.aMeasured || b && s.bMeasured) {
			return s.run.at
		}
	}
	return m.end
}

// truth is what S3 stores to m.end of A's data and B's, in GB-months, as
// reconcile can know it (see the model's doc): storage, and the rest of
// each minimum a deletion or a transition before it ends.
func (m *nestModel) truth(l AccrualLedger, seen []modelSeen) float64 {
	var total float64
	span := func(bytes int64, from, to time.Time) {
		if to.After(m.end) {
			to = m.end
		}
		if to.After(from) {
			total += gibOf(bytes) * storageMonths(from, to)
		}
	}
	if a, ok := aEntry(l); ok {
		start, minEnd := a.Start, a.minimumEnd()
		for _, o := range m.own {
			if !m.first(o) {
				span(o.bytes, m.measuredAfter(seen, o.written, false), m.end) // a write of A's own, never deleted
				continue
			}
			left := m.end
			if !o.gone.IsZero() {
				left = o.gone
			}
			if !m.transfer.IsZero() && m.transfer.Before(left) {
				left = m.transfer
				span(o.bytes, m.measuredAfter(seen, m.transfer, false), m.end) // in GLACIER_IR
			}
			span(o.bytes, start, left)
			if left.Before(m.end) {
				span(o.bytes, left, minEnd) // the rest of STANDARD_IA's minimum
			}
		}
	}
	if !m.bRecord.IsZero() {
		start := m.bRecord.Add(m.skewB)
		minEnd := start.AddDate(0, 0, pricingfallback.MinStorageDays(config.StorageClassStandardIA))
		for _, o := range m.bObjects {
			left := m.end
			if !m.bGone.IsZero() {
				left = m.bGone
			}
			span(o.bytes, start, left)
			if left.Before(m.end) {
				span(o.bytes, left, minEnd)
			}
		}
	}
	return total
}

// allowance is how far above the truth the documented allowances let the
// ledger book, in GB-months: each change counted from the snapshot of the
// first run that measures it, and B's objects counted in A's entry from
// the run that counted them there, while B's entry wasn't recorded, to the
// run that cuts them, with that cut's early deletion, once.
func (m *nestModel) allowance(l AccrualLedger, seen []modelSeen) float64 {
	var total float64
	span := func(bytes int64, from, to time.Time) {
		if to.After(m.end) {
			to = m.end
		}
		if to.After(from) {
			total += gibOf(bytes) * storageMonths(from, to)
		}
	}
	a, ok := aEntry(l)
	for _, o := range m.own {
		if !o.gone.IsZero() {
			span(o.bytes, o.gone, m.measuredAfter(seen, o.gone, false))
		}
		if m.first(o) && !m.transfer.IsZero() && (o.gone.IsZero() || m.transfer.Before(o.gone)) {
			span(o.bytes, m.transfer, m.measuredAfter(seen, m.transfer, false))
		}
	}
	if !m.bGone.IsZero() {
		for _, o := range m.bObjects {
			span(o.bytes, m.bGone, m.measuredAfter(seen, m.bGone, true))
		}
	}
	// The window in which A's entry counted B's objects, before B's entry
	// was recorded, and the early deletion of its cut.
	from := -1
	for i, s := range seen {
		if s.counted && s.run.at.Before(m.bRecord) {
			from = i
			break
		}
	}
	if from >= 0 && ok {
		start := seen[from].run.at
		if seen[from].adopted {
			start = a.Start // adopted from its first sighting
		}
		cut := m.end
		for _, s := range seen[from+1:] {
			if s.aMeasured && !s.counted {
				cut = s.run.at
				break
			}
		}
		var bytes int64
		for _, o := range m.bObjects {
			bytes += o.bytes
		}
		span(bytes+m.bManifest, start, cut)
		if cut.Before(m.end) {
			span(bytes, cut, a.minimumEnd())
		}
	}
	return total
}

// describe is m's history and what each run did, for a failure.
func (m *nestModel) describe(seen []modelSeen) string {
	var b strings.Builder
	at := func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		return t.Sub(m.t0).Round(time.Minute).String()
	}
	fmt.Fprintf(&b, "seed %d: A recorded %v (clock %s), B in %q (clock %s): written %s, recorded %s, gone %s; transfer %s; price x%g at %s\n",
		m.seed, m.aRecorded, m.skewA, m.bProject, m.skewB, at(m.bWrite), at(m.bRecord), at(m.bGone), at(m.transfer), m.priceK, at(m.priceAt))
	for _, o := range m.own {
		fmt.Fprintf(&b, "  A's object written %s, gone %s\n", at(o.written), at(o.gone))
	}
	for _, s := range seen {
		fmt.Fprintf(&b, "  run %s project %q adopt %v denied %q forced %v: A measured %v counted B %v, B measured %v: %s\n",
			at(s.run.at), s.run.project, s.run.adopt, s.run.denied, s.run.forced, s.aMeasured, s.counted, s.bMeasured,
			strings.Join(s.codes, ", "))
	}
	return b.String()
}

// modelCheck plays m and reports how what it books compares with the truth.
func modelCheck(t *testing.T, m *nestModel, countDenied bool) (low, high bool, detail string) {
	t.Helper()
	l, seen := m.play(t, countDenied)
	booked, truth, allowed := m.booked(l), m.truth(l, seen), m.allowance(l, seen)
	eps := 1e-9 * math.Max(1, truth)
	excess := booked - truth
	detail = fmt.Sprintf("booked %.9f GB-months, truth %.9f, excess %.9f, allowed %.9f\n%s", booked, truth, excess, allowed, m.describe(seen))
	return excess < -eps, excess > allowed+eps, detail
}

// TestReconcile_ANestedUploadIsNeverBookedLow is the model (see above): no
// history books A and B below what S3 stores, or above it beyond the
// documented allowances.
func TestReconcile_ANestedUploadIsNeverBookedLow(t *testing.T) {
	n, first := modelIterations(t)
	for seed := first; seed < first+uint64(n); seed++ {
		m := newNestModel(seed)
		low, high, detail := modelCheck(t, m, false)
		if low {
			t.Errorf("booked below the truth:\n%s", detail)
		}
		if high {
			t.Errorf("booked above the truth beyond the documented allowances:\n%s", detail)
		}
	}
}

// TestReconcile_TheModelCatchesADeniedNestedListingCountedInTheOuter
// checks that the model would catch the #2718 review's second finding,
// round 3: a lister that counted B's objects in A's on a run S3 denied B's
// location raised A's entry by them after it was cut, and the next run cut
// it again, booked deleted with its early deletion.
func TestReconcile_TheModelCatchesADeniedNestedListingCountedInTheOuter(t *testing.T) {
	for seed := uint64(1); seed <= modelDefaultIterations; seed++ {
		if _, high, _ := modelCheck(t, newNestModel(seed), true); high {
			return
		}
	}
	t.Fatalf("no history of %d booked a denied run's count of B in A's entry beyond the allowances", modelDefaultIterations)
}
