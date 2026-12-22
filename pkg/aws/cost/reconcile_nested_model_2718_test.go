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

// The #2718 review, rounds 3 and 4: a model of an upload, A, at modelOuter,
// an upload stored inside A's root, B, at modelNested, and, in half the
// histories, an upload stored inside B's root, C, at modelDeeper, over 80
// days of random reconcile runs with --apply, each run's ledger the last
// one's. It checks what the ledger books for all three against what S3
// stores, in GB-months of storage and of early deletion (the rest of a
// minimum, as a charge books it), summed over classes:
//
//   - never below it;
//   - above it only by the documented allowances (modelAllowance): a
//     change counted from the snapshot of the first run that measures it
//     (a deletion, a transition, a nested upload's deletion), and a nested
//     upload's objects counted in an outer upload's entry from the run that
//     counted them there, before the nested upload's entry was recorded, to
//     the run that cuts them, with that cut's early deletion, booked once.
//
// What reconcile can't see before a listing finds it, it doesn't book:
// data an upload records is billed from its record's Start, and data it
// first learns of from a listing (a write outside CargoShip under A's root,
// what a lifecycle rule moved into a class, an adoption, from its first
// sighting) from the snapshot that first measures it, as the docs say
// (`resized`, `class_opened`, `adopted`). The model's truth counts them so.
//
// A run's listing of an upload's location counts what the cmd's lister does
// (listReconcileLocationCounting), for each object under the root of an
// upload nested in the listed one's, at any depth: where S3 denied the run
// the location of any upload whose root holds it, below the listed one's,
// it is the shallowest such upload's, in Nested, and the listed upload is
// left unmeasured, with no data counted, where its root holds data of its
// own (#2753); else it is the deepest such upload's whose entry is open and
// whose location the run listed, in Nested; else the listed upload's own. The cmd's tests pin each:
// TestBudgetReconcile_ADeniedNestedLocationLeavesTheOuterUploadUnmeasured,
// and, three levels deep,
// TestBudgetReconcile_ADeniedUploadNestedTwoDeepLeavesTheOuterUploadUnmeasured.
// A lister that gave an object to the deepest listed upload before it looked
// for a denied one below it, as the cmd's did before the #2718 review, round
// 4, books within the allowances too: the outer entry's cut by C's objects
// is the same once-only cut, on an earlier run, its reason naming B.
//
// A listing counts sizes, so it can't tell a deletion from a write beside
// it of as much: a run between them sees nothing change, and books no
// early deletion for the deletion. That holds for any upload, nested or
// not, so the model keeps them apart: a forced run of every project, which
// S3 denies nothing, measures every upload between any two changes of what
// is stored (a deletion of A's, a write of A's, the lifecycle transition, a
// nested upload's first write, its deletion). A's own deletions are of its
// first objects, and come before the transition; nothing written later, or
// moved to GLACIER_IR, is deleted, as a deletion of those, before their own
// minimum and after the entry's, is booked no early deletion (the minimum
// counts from the entry's record).
//
// CARGOSHIP_RECONCILE_MODEL_ITERATIONS runs that many histories, from
// CARGOSHIP_RECONCILE_MODEL_SEED (default 1); -short and the default run
// modelDefaultIterations, from seed 1.

const (
	modelOuter  = "s3://b/nest"
	modelNested = "s3://b/nest/uploads/A/nested"
	modelDeeper = "s3://b/nest/uploads/A/nested/uploads/B/deeper"
	modelMiB    = 1 << 20
	// modelSkew bounds each uploader's clock against the store's and S3's:
	// twice the 15 minutes a reconcile waits after a record (MinAge).
	modelSkew              = 2 * DefaultReconcileMinAge
	modelDefaultIterations = 2000
)

// modelObject is one object of A's own data, or of a nested upload's.
type modelObject struct {
	bytes   int64
	written time.Time // its LastModified, by S3's clock
	gone    time.Time // when it was deleted; zero for never
	class   string    // its class when written
}

// modelNestedUpload is an upload stored inside another's root: B inside
// A's, at modelNested, or C inside B's, at modelDeeper.
type modelNestedUpload struct {
	id, location string
	in           string // the upload whose root it is stored inside
	project      string
	write        time.Time // when its upload stored its objects; zero for never
	record       time.Time // when it recorded its entry, by the store's clock
	skew         time.Duration
	gone         time.Time // when it was deleted, its manifest too; zero for never
	objects      []modelObject
	manifest     int64 // its manifest's size, under the outer roots too
}

// stored reports whether u's objects are stored at t.
func (u *modelNestedUpload) stored(t time.Time) bool {
	return !u.write.IsZero() && u.write.Before(t) && (u.gone.IsZero() || u.gone.After(t))
}

// bytes is the size of u's data objects.
func (u *modelNestedUpload) bytes() int64 {
	var n int64
	for _, o := range u.objects {
		n += o.bytes
	}
	return n
}

// modelRun is one reconcile run of the model, with --apply.
type modelRun struct {
	at      time.Time
	project string // "" for every project
	adopt   bool
	denied  []string // the locations S3 denies the run: only another project's
	forced  bool     // a run of every project that measures every upload between two changes
}

// modelMode is the lister the model mirrors: this build's, or one a review
// found wrong, which a meta-test checks the model catches.
type modelMode int

const (
	modelLister modelMode = iota
	// modelCountDenied counts a nested upload's objects in the outer
	// upload's where S3 denied its location, as the cmd's lister did before
	// the #2718 review, round 3.
	modelCountDenied
	// modelUnrecorded keeps no listing record, so no run proves an outer
	// entry counted a nested upload's objects, as before #2729: the cut by
	// them is booked as deleted, with its early deletion.
	modelUnrecorded
)

// modelObjectID is the i-th object of upload's, or its manifest for -1, as
// a listing finds it (ObjectIdentity).
func modelObjectID(upload string, i int, bytes int64, written time.Time) string {
	return ObjectIdentity(fmt.Sprintf("%s/%d", upload, i), "", bytes, written)
}

// nestModel is one history of A, B, and C.
type nestModel struct {
	seed      uint64
	t0, end   time.Time
	aRecorded bool          // A's upload recorded its entry; else a run with --adopt adopts it
	aRecord   time.Time     // when A's upload recorded it, by the store's clock
	skewA     time.Duration // A's uploader's clock, against the store's
	own       []modelObject // A's own data
	transfer  time.Time     // when a lifecycle rule moves A's own data to GLACIER_IR; zero for never
	nested    []*modelNestedUpload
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
	m := &nestModel{seed: seed, t0: t0, end: t0.AddDate(0, 0, 80)}
	skew := func() time.Duration { return time.Duration(r.Int64N(int64(2*modelSkew)+1)) - modelSkew }
	between := func(from, to time.Time) time.Time {
		if !to.After(from) {
			return from
		}
		return from.Add(time.Duration(r.Int64N(int64(to.Sub(from)))))
	}
	project := func() string {
		if r.Float64() < 0.5 {
			return "q"
		}
		return "p"
	}
	ia := string(config.StorageClassStandardIA)
	m.skewA = skew()
	m.aRecorded = r.Float64() < 0.7
	b := &modelNestedUpload{id: "B", location: modelNested, in: "A", project: project(), skew: skew(), manifest: 20 << 10}
	for range 2 {
		b.objects = append(b.objects, modelObject{bytes: modelMiB, class: ia})
	}
	m.nested = []*modelNestedUpload{b}
	var c *modelNestedUpload
	if r.Float64() < 0.5 {
		c = &modelNestedUpload{id: "C", location: modelDeeper, in: "B", project: project(), skew: skew(), manifest: 12 << 10,
			objects: []modelObject{{bytes: modelMiB, class: ia}}}
		m.nested = append(m.nested, c)
	}
	for range 4 {
		m.own = append(m.own, modelObject{bytes: modelMiB, written: t0, class: ia})
	}
	m.aRecord = t0.Add(10 * time.Minute)
	write := func(u *modelNestedUpload, at time.Time) {
		u.write = at
		u.record = at.Add(10*time.Minute + time.Duration(r.Int64N(int64(8*time.Hour))))
		for i := range u.objects {
			u.objects[i].written = at
		}
	}
	changesFrom := t0.Add(time.Hour)
	var kinds []string
	if !m.aRecorded {
		// A run that records A's first sighting, then one that adopts it.
		// B may store its objects before either: before the sighting, A's
		// entry is adopted from a time before B's were written.
		sighted := between(t0.Add(2*time.Hour), t0.Add(12*time.Hour))
		adopted := between(sighted.Add(4*time.Hour), sighted.Add(72*time.Hour))
		switch x := r.Float64(); {
		case x < 0.25:
			write(b, between(t0.Add(30*time.Minute), sighted.Add(-30*time.Minute)))
		case x < 0.5:
			write(b, between(sighted.Add(30*time.Minute), adopted.Add(-2*time.Hour)))
		}
		m.runs = append(m.runs, modelRun{at: sighted, project: "p", forced: true},
			modelRun{at: adopted, project: "p", adopt: true, forced: true})
		changesFrom = adopted.Add(time.Hour)
	}

	// The changes, in a random order: up to two deletions of A's first
	// objects, a write of A's own, B's first write unless it came before
	// A's adoption, C's after B's, each nested upload's deletion after its
	// write, and a transition, last. A forced run measures every upload
	// between each two.
	for range r.IntN(3) {
		kinds = append(kinds, "delete")
	}
	if r.Float64() < 0.5 {
		kinds = append(kinds, "write")
	}
	if b.write.IsZero() {
		kinds = append(kinds, "b")
	}
	r.Shuffle(len(kinds), func(i, j int) { kinds[i], kinds[j] = kinds[j], kinds[i] })
	after := func(kind, first string) {
		from := slices.Index(kinds, first) + 1 // 0 where first came before these
		i := from + r.IntN(len(kinds)-from+1)
		kinds = slices.Insert(kinds, i, kind)
	}
	if c != nil {
		after("c", "b")
		if r.Float64() < 0.3 {
			after("c-gone", "c")
		}
	}
	if r.Float64() < 0.4 {
		after("b-gone", "b")
	}
	if r.Float64() < 0.4 {
		kinds = append(kinds, "transfer")
	}
	at, prev := changesFrom, time.Time{}
	deleted := 0
	for _, k := range kinds {
		at = at.Add(6*time.Hour + time.Duration(r.Int64N(int64(9*24*time.Hour))))
		switch k {
		case "b-gone":
			at = latest(at, b.record.Add(24*time.Hour))
		case "c-gone":
			at = latest(at, c.record.Add(24*time.Hour))
		}
		if !prev.IsZero() {
			m.runs = append(m.runs, modelRun{at: between(prev.Add(time.Hour), at.Add(-time.Hour)), forced: true})
		}
		switch k {
		case "b":
			write(b, at)
		case "c":
			write(c, at)
		case "b-gone":
			b.gone = at
		case "c-gone":
			c.gone = at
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
	if m.end.Before(prev.Add(4 * time.Hour)) {
		m.end = prev.Add(4 * time.Hour)
	}
	if r.Float64() < 0.5 {
		m.priceAt, m.priceK = between(t0, m.end), []float64{0.8, 1.25}[r.IntN(2)]
	}
	// Random runs, two near each nested upload's record, none within 20
	// minutes before a forced run, which would leave an upload recent then.
	forced := slices.Clone(m.runs)
	var times []time.Time
	for range 6 + r.IntN(9) {
		times = append(times, between(t0.Add(time.Hour), m.end.Add(-3*time.Hour)))
	}
	for _, u := range m.nested {
		for range 2 {
			times = append(times, u.record.Add(time.Duration(r.Int64N(int64(100*time.Minute)))-40*time.Minute))
		}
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
		default:
			run.project = "q"
			if r.Float64() < 0.3 {
				run.denied = append(run.denied, modelOuter)
			}
		}
		if run.project != "" {
			for _, u := range m.nested {
				if u.project != run.project && r.Float64() < 0.5 {
					run.denied = append(run.denied, u.location)
				}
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

// locationOf is upload's location.
func (m *nestModel) locationOf(upload string) string {
	if upload == "A" {
		return modelOuter
	}
	for _, u := range m.nested {
		if u.id == upload {
			return u.location
		}
	}
	return ""
}

// chain is the uploads whose roots hold u's objects below outer's, outer's
// first: [B] for B in A, [B, C] for C in A, [C] for C in B; nil where u
// isn't stored inside outer's root.
func (m *nestModel) chain(outer string, u *modelNestedUpload) []*modelNestedUpload {
	var up []*modelNestedUpload
	for v := u; ; {
		up = append(up, v)
		if v.in == outer {
			slices.Reverse(up)
			return up
		}
		i := slices.IndexFunc(m.nested, func(x *modelNestedUpload) bool { return x.id == v.in })
		if i < 0 {
			return nil
		}
		v = m.nested[i]
	}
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

// modelCounted is, by the upload a listing was of, the nested uploads whose
// objects it counted in its own data.
type modelCounted map[string]map[string]bool

// listings is what run's listings find, as the cmd's lister (mode) counts
// them, with the locations S3 denied the run and those it is given, and
// what each listing counted of a nested upload's objects in the listed
// upload's.
func (m *nestModel) listings(l AccrualLedger, run modelRun, mode modelMode) (ls []ReconcileListing, unlisted, given []string,
	counted modelCounted) {
	t := run.at
	counted = modelCounted{}
	open := map[string]bool{"A": openOf(l, "A", modelOuter)}
	for _, u := range m.nested {
		open[u.id] = openOf(l, u.id, u.location)
	}
	denied := func(upload string) bool { return slices.Contains(run.denied, m.locationOf(upload)) }
	if !open["A"] {
		given = []string{modelOuter} // --location, to find A
	}
	listed := map[string]bool{"A": !open["A"] || !denied("A")}
	for _, u := range m.nested {
		listed[u.id] = open[u.id] && !denied(u.id)
	}
	for _, id := range append([]string{"A"}, "B", "C") {
		if open[id] && denied(id) {
			unlisted = append(unlisted, m.locationOf(id))
		}
	}
	std := string(config.StorageClassStandard)
	// list is the listing of outer's location: its own objects, and those
	// of the uploads nested in its root.
	list := func(outer string, own ListedUpload, has bool) ReconcileListing {
		var nested, deniedNested []ListedNested
		why := ""
		for _, u := range m.nested {
			ch := m.chain(outer, u)
			if ch == nil || !u.stored(t) {
				continue
			}
			var deniedIn, locatedIn *modelNestedUpload
			for _, v := range ch {
				if open[v.id] && denied(v.id) && deniedIn == nil {
					deniedIn = v
				}
				if listed[v.id] {
					locatedIn = v
				}
			}
			switch {
			case mode == modelLister && deniedIn != nil:
				if why == "" {
					why = fmt.Sprintf("S3 denied listing %q, where an upload stored inside its root is recorded", deniedIn.location)
				}
				// #2753: its objects are its own, counted in no upload's,
				// each as listed, as the cmd's lister keeps them.
				for i, o := range u.objects {
					deniedNested = append(deniedNested, ListedNested{Upload: deniedIn.id, Location: deniedIn.location, Class: o.class,
						Bytes: o.bytes, Object: modelObjectID(u.id, i, o.bytes, o.written)})
				}
				deniedNested = append(deniedNested, ListedNested{Upload: deniedIn.id, Location: deniedIn.location, Class: std,
					Bytes: u.manifest, Object: modelObjectID(u.id, -1, u.manifest, u.write)})
				continue
			case locatedIn != nil:
				for i, o := range u.objects {
					nested = append(nested, ListedNested{Upload: locatedIn.id, Location: locatedIn.location, Class: o.class, Bytes: o.bytes,
						Object: modelObjectID(u.id, i, o.bytes, o.written)})
				}
				nested = append(nested, ListedNested{Upload: locatedIn.id, Location: locatedIn.location, Class: std, Bytes: u.manifest,
					Object: modelObjectID(u.id, -1, u.manifest, u.write)})
				continue
			}
			// #2729: counted in the outer upload's, and kept in its Within,
			// as the cmd's lister keeps them.
			for i, o := range u.objects {
				addTo(&own, o.class, o.bytes, o.written)
				own.Within = append(own.Within, ListedNested{Upload: u.id, Location: u.location, Class: o.class, Bytes: o.bytes,
					Object: modelObjectID(u.id, i, o.bytes, o.written)})
			}
			addTo(&own, std, u.manifest, u.write)
			own.Within = append(own.Within, ListedNested{Upload: u.id, Location: u.location, Class: std, Bytes: u.manifest,
				Object: modelObjectID(u.id, -1, u.manifest, u.write)})
			has = true
			if counted[outer] == nil {
				counted[outer] = map[string]bool{}
			}
			counted[outer][u.id] = true
		}
		up := map[string]ListedUpload{}
		x := listingAt(m.locationOf(outer), up)
		switch {
		case why != "" && len(own.Data) > 0: // #2753: only where its root holds data of its own
			own.Data, own.Small, own.Nested, own.Within = nil, nil, nil, nil
			own.Unmeasured = why
			delete(counted, outer)
			up[outer] = own
		case has:
			own.Nested = append(nested, deniedNested...)
			up[outer] = own
		case len(nested)+len(deniedNested) > 0:
			x.Nested = map[string][]ListedNested{outer: append(nested, deniedNested...)}
		}
		return x
	}
	if listed["A"] {
		a := ListedUpload{Manifest: true, Newest: m.t0}
		for _, o := range m.own {
			if o.stored(t) {
				addTo(&a, m.classAt(o, t), o.bytes, o.written)
			}
		}
		ls = append(ls, list("A", a, true))
	}
	for _, u := range m.nested {
		if !listed[u.id] {
			continue
		}
		own, has := ListedUpload{}, u.stored(t)
		if has {
			own.Manifest = true
			for _, o := range u.objects {
				addTo(&own, o.class, o.bytes, o.written)
			}
		}
		ls = append(ls, list(u.id, own, has))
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

// modelSeen is what one run did of A, B, and C.
type modelSeen struct {
	run      modelRun
	measured map[string]bool // its listing of the upload counted its data, and it reconciled its entries, or adopted A
	counted  modelCounted    // the nested uploads whose objects a listing it measured counted in the listed upload's
	adopted  bool
	codes    []string
}

// play runs m's history: each run's ledger is the last one's, with each
// upload's entry once it recorded it, its listings as mode counts them.
func (m *nestModel) play(t *testing.T, mode modelMode) (AccrualLedger, []modelSeen) {
	t.Helper()
	var l AccrualLedger
	if m.aRecorded {
		l.Entries = append(l.Entries, modelEntry("A", "p", modelOuter, 4*modelMiB, 4, m.aRecord.Add(m.skewA)))
	}
	added := map[string]bool{}
	var seen []modelSeen
	var record map[string]ListingRecord // the listing record, as each run leaves it (#2729)
	for _, run := range m.runs {
		for _, u := range m.nested {
			if !added[u.id] && !u.record.IsZero() && u.record.Before(run.at) {
				l.Entries = append(l.Entries, modelEntry(u.id, u.project, u.location, u.bytes(), int64(len(u.objects)), u.record.Add(u.skew)))
				added[u.id] = true
			}
		}
		open := map[string]bool{"A": openOf(l, "A", modelOuter)}
		project := map[string]string{"A": "p"}
		for _, u := range m.nested {
			open[u.id], project[u.id] = openOf(l, u.id, u.location), u.project
		}
		ls, unlisted, given, counted := m.listings(l, run, mode)
		req := ReconcileRequest{Project: run.project, At: run.at, MinAge: DefaultReconcileMinAge, Listings: ls, Unlisted: unlisted,
			Given: given, Adopt: run.adopt}
		req.listed = record
		out, rep, err := planReconcile(l, req, testOpen, m.reprice)
		require.NoError(t, err, "seed %d, run at %s", m.seed, run.at)
		require.NoError(t, out.Validate(), "seed %d, run at %s", m.seed, run.at)
		l = out
		if mode != modelUnrecorded { // #2729: each run with --apply records its listings
			record, _ = mergeListings(record, listingsOf(req, rep))
			for key, r := range record {
				require.NoError(t, r.validate(), "seed %d, run at %s: the record of %s", m.seed, run.at, key)
			}
		}
		s := modelSeen{run: run, measured: map[string]bool{}, counted: modelCounted{}}
		skipped := func(upload string) bool {
			return slices.ContainsFunc(rep.Skipped, func(x ReconcileSkip) bool { return x.UploadID == upload })
		}
		s.adopted = slices.ContainsFunc(rep.Changes, func(c ReconcileChange) bool { return c.UploadID == "A" && c.Code == ReconcileAdopted })
		for id := range open {
			listedHere := slices.ContainsFunc(ls, func(x ReconcileListing) bool { return x.Location == m.locationOf(id) })
			mine := run.project == "" || run.project == project[id]
			s.measured[id] = listedHere && mine && (open[id] && !skipped(id) || id == "A" && s.adopted)
			if s.measured[id] {
				s.counted[id] = counted[id]
			}
		}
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

// firstEntry is upload's first entry in STANDARD_IA, which stands for its
// first objects: its upload's record, or A's adoption.
func firstEntry(l AccrualLedger, upload string) (AccrualEntry, bool) {
	var a AccrualEntry
	found := false
	for _, e := range l.Entries {
		if e.UploadID == upload && e.listedClass() == string(config.StorageClassStandardIA) && (!found || e.Start.Before(a.Start)) {
			a, found = e, true
		}
	}
	return a, found
}

// measuredAfter is the first run of seen after at that measured upload,
// and m.end where none did.
func (m *nestModel) measuredAfter(seen []modelSeen, at time.Time, upload string) time.Time {
	for _, s := range seen {
		if s.run.at.After(at) && s.measured[upload] {
			return s.run.at
		}
	}
	return m.end
}

// truth is what S3 stores to m.end of A's data, B's and C's, in GB-months,
// as reconcile can know it (see the model's doc): storage, and the rest of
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
	if a, ok := firstEntry(l, "A"); ok {
		start, minEnd := a.Start, a.minimumEnd()
		for _, o := range m.own {
			if !m.first(o) {
				span(o.bytes, m.measuredAfter(seen, o.written, "A"), m.end) // a write of A's own, never deleted
				continue
			}
			left := m.end
			if !o.gone.IsZero() {
				left = o.gone
			}
			if !m.transfer.IsZero() && m.transfer.Before(left) {
				left = m.transfer
				span(o.bytes, m.measuredAfter(seen, m.transfer, "A"), m.end) // in GLACIER_IR
			}
			span(o.bytes, start, left)
			if left.Before(m.end) {
				span(o.bytes, left, minEnd) // the rest of STANDARD_IA's minimum
			}
		}
	}
	for _, u := range m.nested {
		if u.record.IsZero() {
			continue
		}
		start := u.record.Add(u.skew)
		minEnd := start.AddDate(0, 0, pricingfallback.MinStorageDays(config.StorageClassStandardIA))
		left := m.end
		if !u.gone.IsZero() {
			left = u.gone
		}
		span(u.bytes(), start, left)
		if left.Before(m.end) {
			span(u.bytes(), left, minEnd)
		}
	}
	return total
}

// allowance is how far above the truth the documented allowances let the
// ledger book, in GB-months: each change counted from the snapshot of the
// first run that measures it, and a nested upload's objects counted in an
// outer upload's entry from the run that counted them there, while the
// nested upload's entry wasn't recorded, to the run that cuts them, with
// that cut's early deletion, once.
func (m *nestModel) allowance(l AccrualLedger, seen []modelSeen, mode modelMode) float64 {
	var total float64
	span := func(bytes int64, from, to time.Time) {
		if to.After(m.end) {
			to = m.end
		}
		if to.After(from) {
			total += gibOf(bytes) * storageMonths(from, to)
		}
	}
	for _, o := range m.own {
		if !o.gone.IsZero() {
			span(o.bytes, o.gone, m.measuredAfter(seen, o.gone, "A"))
		}
		if m.first(o) && !m.transfer.IsZero() && (o.gone.IsZero() || m.transfer.Before(o.gone)) {
			span(o.bytes, m.transfer, m.measuredAfter(seen, m.transfer, "A"))
		}
	}
	for _, u := range m.nested {
		if !u.gone.IsZero() {
			span(u.bytes(), u.gone, m.measuredAfter(seen, u.gone, u.id))
		}
	}
	// Each window in which an outer upload's entry counted a nested
	// upload's objects, before the nested upload's entry was recorded, and
	// the early deletion of its cut.
	for _, outer := range []string{"A", "B"} {
		e, ok := firstEntry(l, outer)
		if !ok {
			continue
		}
		for _, u := range m.nested {
			from := slices.IndexFunc(seen, func(s modelSeen) bool { return s.counted[outer][u.id] && s.run.at.Before(u.record) })
			if from < 0 {
				continue
			}
			start := seen[from].run.at
			if outer == "A" && seen[from].adopted {
				start = e.Start // adopted from its first sighting
			}
			cut := m.end
			for _, s := range seen[from+1:] {
				if s.measured[outer] && !s.counted[outer][u.id] {
					cut = s.run.at
					break
				}
			}
			span(u.bytes()+u.manifest, start, cut)
			// #2729: where the nested upload's objects are still stored at
			// the cut, the listing record proves the outer entry counted
			// them, so the cut is a count made twice, with no early
			// deletion. Where they were deleted first, it is booked as
			// deleted, with its early deletion.
			if cut.Before(m.end) && (mode == modelUnrecorded || !u.stored(cut)) {
				span(u.bytes(), cut, e.minimumEnd())
			}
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
	fmt.Fprintf(&b, "seed %d: A recorded %v (clock %s); transfer %s; price x%g at %s\n",
		m.seed, m.aRecorded, m.skewA, at(m.transfer), m.priceK, at(m.priceAt))
	for _, u := range m.nested {
		fmt.Fprintf(&b, "  %s in %s, project %q (clock %s): written %s, recorded %s, gone %s\n",
			u.id, u.in, u.project, u.skew, at(u.write), at(u.record), at(u.gone))
	}
	for _, o := range m.own {
		fmt.Fprintf(&b, "  A's object written %s, gone %s\n", at(o.written), at(o.gone))
	}
	for _, s := range seen {
		fmt.Fprintf(&b, "  run %s project %q adopt %v denied %q forced %v: measured %v counted %v: %s\n",
			at(s.run.at), s.run.project, s.run.adopt, s.run.denied, s.run.forced, s.measured, s.counted, strings.Join(s.codes, ", "))
	}
	return b.String()
}

// modelCheck plays m and reports how what it books compares with the truth.
func modelCheck(t *testing.T, m *nestModel, mode modelMode) (low, high bool, detail string) {
	t.Helper()
	l, seen := m.play(t, mode)
	booked, truth, allowed := m.booked(l), m.truth(l, seen), m.allowance(l, seen, mode)
	eps := 1e-9 * math.Max(1, truth)
	excess := booked - truth
	detail = fmt.Sprintf("booked %.9f GB-months, truth %.9f, excess %.9f, allowed %.9f\n%s", booked, truth, excess, allowed, m.describe(seen))
	return excess < -eps, excess > allowed+eps, detail
}

// TestReconcile_ANestedUploadIsNeverBookedLow is the model (see above): no
// history books A, B, and C below what S3 stores, or above it beyond the
// documented allowances.
func TestReconcile_ANestedUploadIsNeverBookedLow(t *testing.T) {
	n, first := modelIterations(t)
	for seed := first; seed < first+uint64(n); seed++ {
		m := newNestModel(seed)
		low, high, detail := modelCheck(t, m, modelLister)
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
		if _, high, _ := modelCheck(t, newNestModel(seed), modelCountDenied); high {
			return
		}
	}
	t.Fatalf("no history of %d booked a denied run's count of B in A's entry beyond the allowances", modelDefaultIterations)
}

// TestReconcile_TheModelCatchesANestedCountMadeTwiceBookedDeleted checks
// that the model holds this build to #2729: with no listing record, a cut
// of an outer entry by a nested upload's objects it counted, still stored,
// is booked deleted, with its early deletion, which the allowances no
// longer allow where a record proves the count.
func TestReconcile_TheModelCatchesANestedCountMadeTwiceBookedDeleted(t *testing.T) {
	for seed := uint64(1); seed <= modelDefaultIterations; seed++ {
		m := newNestModel(seed)
		l, seen := m.play(t, modelUnrecorded)
		booked, truth, allowed := m.booked(l), m.truth(l, seen), m.allowance(l, seen, modelLister)
		if booked-truth > allowed+1e-9*math.Max(1, truth) {
			return
		}
	}
	t.Fatalf("no history of %d booked an unrecorded nested cut's early deletion beyond the allowances", modelDefaultIterations)
}
