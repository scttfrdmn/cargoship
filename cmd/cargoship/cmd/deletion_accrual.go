package cmd

// What `delete`, `dataset prune`, `scuttle` and `ghostship scuttle
// --purge-data` delete of an upload is recorded in the budget store as closes
// of its accrual entries (#1473), so deleted data stops accruing.
//
// The uploads recorded are those the keys it deletes are objects of
// (uploadOwners), not only those it set out to delete (#1941 review): a
// compacted manifest names objects under the roots of the versions an
// earlier prune deleted, which a later prune or delete deletes through it,
// and a scuttle deletes whatever is under its prefix, entries with no
// location among them (recorded before v0.52.0), which the budget store
// matches by upload ID. A key is one upload's object, the one whose root it
// is under (#1941 review r3). Each lists the uploads' roots just before it
// deletes, and again after:
//   - what it deleted of the upload is the data objects the listing before
//     found that S3 confirmed deleted and the listing after doesn't find (one
//     stored again since isn't deleted);
//   - what is left is what the listing after finds, never what the listing
//     before found less what was deleted: a prune running at the same time
//     may have deleted more, and a count from before would leave that open,
//     erring high (8 GiB against a true 4, #1913 review);
//   - none of its data left is a whole deletion, which closes every entry of
//     the upload under its location.
//
// Data objects are counted as `budget reconcile` counts them
// (listReconcileLocation): every object under the upload's roots but its
// final manifests and control objects. It is recorded only when a budget
// store exists, and best-effort, as recording an upload is: the objects are
// deleted whatever it does, so a failure is a warning, and `budget
// reconcile` closes what it left open.

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// uploadAt is upload id, stored under prefix.
type uploadAt struct {
	prefix, id string
}

// owns reports whether key is under one of u's roots, and whether it is one
// of u's data objects there, as `budget reconcile` counts them.
func (u uploadAt) owns(key string) (under, data bool) {
	for _, lp := range manifest.UploadsPrefixes(u.prefix) {
		if id, name, ok := manifest.UploadIDFromKey(lp, key); ok && id == u.id {
			return true, !isFinalManifestName(name) && !isUploadControlObject(name)
		}
	}
	return false, false
}

// uploadsOfKey is the uploads key may be an object of, outermost first: for
// each uploads/<id>/ in it that starts a path segment and has a name after
// it, upload <id> at the prefix before it, normalized, so that a writer's
// before #1012 (p//uploads/) is p's, as owns finds it. A prefix or an
// object's name with a segment named uploads gives more than one, of which
// the key is one's object (uploadOwners): uploads/2024/uploads/<x>/a.txt is
// x's, and so is <x>'s files/uploads/<y>/f.txt, not y's.
func uploadsOfKey(key string) []uploadAt {
	var out []uploadAt
	for _, c := range candidatesOfKey(key) {
		out = append(out, c.upload)
	}
	return out
}

// keyCandidate is an upload a key may be an object of, and the key's name
// under its root.
type keyCandidate struct {
	upload uploadAt
	name   string
}

// candidatesOfKey is uploadsOfKey, with the key's name under each.
func candidatesOfKey(key string) []keyCandidate {
	const seg = "uploads/"
	var out []keyCandidate
	for i := 0; i < len(key); {
		j := strings.Index(key[i:], seg)
		if j < 0 {
			break
		}
		at := i + j
		if at == 0 || key[at-1] == '/' {
			if id, name, ok := manifest.UploadIDFromKey(key[:at+len(seg)], key); ok {
				out = append(out, keyCandidate{upload: uploadAt{prefix: manifest.NormalizePrefix(key[:at]), id: id}, name: name})
			}
		}
		i = at + 1
	}
	return out
}

// uploadOwners says which upload a listed key is an object of: of those it
// may be (uploadsOfKey), the outermost that is an upload, one the budget
// store has an open entry of (tracked, by ID) or whose final manifest or
// control object (isUploadControlObject: a partial manifest, as an
// interrupted upload leaves, or a compaction's copy of a final manifest) a
// listing found (#1941 review r4). A key under an upload's root is that
// upload's object, whatever its name holds below it: a direct upload of a
// local mirror of a bucket stores <x>/files/uploads/<y>/f.txt, which is x's,
// and deleting it leaves y, stored elsewhere, open (#1941 review r3). The
// first candidate isn't always the upload, since a prefix may hold a
// segment named uploads (uploads/2024/), and an upload ID's shape isn't
// checked. A key with no candidate that is an upload is none's. A candidate
// with no entry and none of those objects listed is taken for a prefix, so
// the one case it errs in is an upload with no entry and no final or
// partial manifest (each deleted, or none stored yet) holding a copy of the
// root of an upload whose entry has no location (recorded before v0.52.0):
// a deletion of the copy closes that entry. A located entry isn't closed so,
// since a deletion leaves an entry recorded under another location
// (cost.DeletionElsewhere).
type uploadOwners struct {
	tracked   map[string]bool
	manifests map[uploadAt]bool
}

// newUploadOwners is the uploadOwners of tracked, and of the final manifests
// and control objects listings found.
func newUploadOwners(tracked map[string]bool, listings ...map[string]listedObject) uploadOwners {
	o := uploadOwners{tracked: tracked, manifests: map[uploadAt]bool{}}
	for _, l := range listings {
		for k := range l {
			for _, c := range candidatesOfKey(k) {
				if isFinalManifestName(c.name) || isUploadControlObject(c.name) {
					o.manifests[c.upload] = true
				}
			}
		}
	}
	return o
}

// of is the upload key is an object of, and false when it is none's.
func (o uploadOwners) of(key string) (uploadAt, bool) {
	for _, u := range uploadsOfKey(key) {
		if o.tracked[u.id] || o.manifests[u] {
			return u, true
		}
	}
	return uploadAt{}, false
}

// withUploadsOf is uploads, then every other upload keys are objects of
// (uploadsOfKey), sorted, each once, with its prefix normalized.
func withUploadsOf(uploads []uploadAt, keys []string) []uploadAt {
	seen := map[uploadAt]bool{}
	out := make([]uploadAt, 0, len(uploads))
	for _, u := range uploads {
		u.prefix = manifest.NormalizePrefix(u.prefix)
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	var more []uploadAt
	for _, k := range keys {
		for _, u := range uploadsOfKey(k) {
			if !seen[u] {
				seen[u] = true
				more = append(more, u)
			}
		}
	}
	slices.SortFunc(more, func(a, b uploadAt) int {
		return cmp.Or(strings.Compare(a.prefix, b.prefix), strings.Compare(a.id, b.id))
	})
	return append(out, more...)
}

// byUpload is objects divided by the upload each is an object of (owners),
// each in one; an object that is none's is left out.
func byUpload(objects map[string]listedObject, owners uploadOwners) map[uploadAt]map[string]listedObject {
	out := map[uploadAt]map[string]listedObject{}
	for k, o := range objects {
		u, ok := owners.of(k)
		if !ok {
			continue
		}
		if out[u] == nil {
			out[u] = map[string]listedObject{}
		}
		out[u][k] = o
	}
	return out
}

// balanceChunk is the chunk ID of key when it is one of u's objects named as
// `balance --execute` names the chunks it writes,
// shard-N/chunk-rebalance-M.tar[.zst] under u's root (pipeline's
// executeRebalancing): M, which the budget store divides an upload's data
// into cohorts by (#1473).
func (u uploadAt) balanceChunk(key string) (int64, bool) {
	for _, lp := range manifest.UploadsPrefixes(u.prefix) {
		if id, name, ok := manifest.UploadIDFromKey(lp, key); ok && id == u.id {
			_, m, ok := parseBalanceChunkName(name)
			return int64(m), ok
		}
	}
	return 0, false
}

// rootsOf is the roots of uploads (uploadRoots), each once.
func rootsOf(uploads []uploadAt) []string {
	var roots []string
	for _, u := range uploads {
		for _, r := range uploadRoots(u.prefix, u.id) {
			if !slices.Contains(roots, r) {
				roots = append(roots, r)
			}
		}
	}
	return roots
}

// listedObject is an object as a listing found it: the storage class S3
// lists it in (listedClassOf) and its size.
type listedObject struct {
	class string
	size  int64
}

// listedObjectOf is o as a listing found it.
func listedObjectOf(o s3types.Object) listedObject {
	return listedObject{class: listedClassOf(o), size: aws.ToInt64(o.Size)}
}

// listObjectsUnder lists every object under each of prefixes in bucket, by
// key. A bucket S3 answers doesn't exist is an error: a deletion's listing
// that can't say what is left records nothing.
func listObjectsUnder(ctx context.Context, client s3.ListObjectsV2APIClient, bucket string, prefixes []string) (map[string]listedObject, error) {
	out := map[string]listedObject{}
	for _, p := range prefixes {
		missing, err := listEveryObject(ctx, client, bucket, p, func(o s3types.Object) { out[aws.ToString(o.Key)] = listedObjectOf(o) })
		switch {
		case err != nil:
			return nil, err
		case missing:
			return nil, fmt.Errorf("list %q: S3 answers that the bucket doesn't exist", "s3://"+bucket+"/"+p)
		}
	}
	return out, nil
}

// accrualDeletionOf is what a deletion did to u's data under bucket, for
// cost.Manager.RecordDeletion. before and after are listings of (at least)
// u's roots made just before the deletion and after it, and confirmed is
// the keys S3 confirmed it deleted. ok is false when it deleted none of u's
// objects, or none of its data while some is left: there is nothing to
// record. A deletion that isn't whole gives its balance chunks (Chunks), each
// it deleted and each left in a class it deleted data in, so the budget
// store closes each against its cohort (#1473).
func accrualDeletionOf(bucket string, u uploadAt, reason cost.CloseReason, before, after map[string]listedObject, confirmed map[string]bool) (cost.AccrualDeletion, bool) {
	d := cost.AccrualDeletion{UploadID: u.id, Location: cost.UploadLocation(bucket, u.prefix), Reason: reason}
	deleted := false
	classes := map[string]cost.DeletedClass{}
	var chunks []cost.DeletedChunk
	for k, o := range before {
		under, data := u.owns(k)
		if _, stored := after[k]; !under || !confirmed[k] || stored {
			continue
		}
		deleted = true
		if data {
			c := classes[o.class]
			c.DeletedBytes += o.size
			c.DeletedObjects++
			classes[o.class] = c
			if id, ok := u.balanceChunk(k); ok {
				chunks = append(chunks, cost.DeletedChunk{ListedChunk: cost.ListedChunk{ID: id, Class: o.class, Bytes: o.size}, Deleted: true})
			}
		}
	}
	left := map[string]cost.ListedClass{}
	var kept []cost.DeletedChunk
	for k, o := range after {
		if _, data := u.owns(k); data {
			l := left[o.class]
			l.Bytes += o.size
			l.Objects++
			left[o.class] = l
			if id, ok := u.balanceChunk(k); ok {
				kept = append(kept, cost.DeletedChunk{ListedChunk: cost.ListedChunk{ID: id, Class: o.class, Bytes: o.size}})
			}
		}
	}
	switch {
	case !deleted:
		return d, false
	case len(left) == 0:
		d.Whole = true
		return d, true
	case len(classes) == 0:
		return d, false
	}
	for class, c := range classes {
		c.RemainingBytes, c.RemainingObjects = left[class].Bytes, left[class].Objects
		classes[class] = c
	}
	for _, c := range kept {
		if _, ok := classes[c.Class]; ok {
			chunks = append(chunks, c)
		}
	}
	slices.SortFunc(chunks, func(a, b cost.DeletedChunk) int {
		return cmp.Or(cmp.Compare(a.ID, b.ID), strings.Compare(a.Class, b.Class), cmp.Compare(a.Bytes, b.Bytes), compareBool(a.Deleted, b.Deleted))
	})
	d.Classes, d.Chunks = classes, chunks
	return d, true
}

// compareBool orders false before true.
func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case !a:
		return -1
	}
	return 1
}

// deletionRecord records in the budget store what a deletion of uploads in
// bucket does to them, from a listing of their roots made just before it.
// A nil deletionRecord records nothing.
type deletionRecord struct {
	client  s3.ListObjectsV2APIClient
	bucket  string
	reason  cost.CloseReason
	uploads []uploadAt
	// roots is what the listings list: every root of uploads, or a prefix
	// they are all under.
	roots  []string
	before map[string]listedObject
}

// listBeforeDeletion lists the roots of uploads in bucket, and of every other
// upload keys are objects of (withUploadsOf), just before keys are deleted,
// for a deletionRecord. It returns nil, recording nothing, when there is no
// budget store or nothing to record; and, with a warning on errW, when the
// listing fails.
func listBeforeDeletion(ctx context.Context, errW io.Writer, client s3.ListObjectsV2APIClient, bucket string, reason cost.CloseReason,
	uploads []uploadAt, keys []string) *deletionRecord {
	if len(uploads) == 0 || !budgetStoreExists() {
		return nil
	}
	uploads = withUploadsOf(uploads, keys)
	roots := rootsOf(uploads)
	before, err := listObjectsUnder(ctx, client, bucket, roots)
	if err != nil {
		warnUnrecordedDeletion(errW, err)
		return nil
	}
	return &deletionRecord{client: client, bucket: bucket, reason: reason, uploads: uploads, roots: roots, before: before}
}

// listBeforeSweep is listBeforeDeletion for a deletion of every object under
// prefix in bucket (a scuttle, a purge). Its uploads are those the objects
// under prefix are objects of (uploadsOfKey), and before is the deletion's
// own listing of prefix, or nil to list it here.
func listBeforeSweep(ctx context.Context, errW io.Writer, client s3.ListObjectsV2APIClient, bucket, prefix string,
	reason cost.CloseReason, before map[string]listedObject) *deletionRecord {
	if !budgetStoreExists() {
		return nil
	}
	if before == nil {
		var err error
		if before, err = listObjectsUnder(ctx, client, bucket, []string{prefix}); err != nil {
			warnUnrecordedDeletion(errW, err)
			return nil
		}
	}
	uploads := withUploadsOf(nil, slices.Collect(maps.Keys(before)))
	if len(uploads) == 0 {
		return nil
	}
	return &deletionRecord{client: client, bucket: bucket, reason: reason, uploads: uploads, roots: []string{prefix}, before: before}
}

// warnUnrecordedDeletion says on errW that a deletion isn't recorded in the
// budget store, and why.
func warnUnrecordedDeletion(errW io.Writer, err error) {
	_, _ = fmt.Fprintf(errW, "⚠️  The budget store doesn't record this deletion: %v. What it deletes accrues there until "+
		"`cargoship budget reconcile --apply` finds it gone.\n", err)
}

// record lists r's roots again, now that the deletion is done, and records
// what S3 confirmed deleted of each upload the budget store has an open
// entry of (confirmed, its keys), saying on w what it closed and on errW what
// it couldn't record.
func (r *deletionRecord) record(ctx context.Context, w, errW io.Writer, confirmed []string) {
	if r == nil || len(confirmed) == 0 {
		return
	}
	after, err := listObjectsUnder(ctx, r.client, r.bucket, r.roots)
	if err != nil {
		warnUnrecordedDeletion(errW, fmt.Errorf("listing what is left after it: %w", err))
		return
	}
	mgr, err := loadCostManager(ctx)
	if err != nil {
		warnUnrecordedDeletion(errW, err)
		return
	}
	done := make(map[string]bool, len(confirmed))
	for _, k := range confirmed {
		done[k] = true
	}
	tracked := uploadsWithOpenEntries(mgr.AccrualLedger())
	owners := newUploadOwners(tracked, r.before, after)
	before, left := byUpload(r.before, owners), byUpload(after, owners)
	var ds []cost.AccrualDeletion
	for _, u := range r.uploads {
		if !tracked[u.id] {
			continue
		}
		if d, ok := accrualDeletionOf(r.bucket, u, r.reason, before[u], left[u], done); ok {
			ds = append(ds, d)
		}
	}
	recordDeletionsWith(ctx, mgr, w, errW, ds)
}

// uploadsWithOpenEntries is the IDs of the uploads l has an open entry of,
// wherever it is recorded: those a deletion may close.
func uploadsWithOpenEntries(l cost.AccrualLedger) map[string]bool {
	out := map[string]bool{}
	for _, e := range l.Entries {
		if _, closed := e.ClosedAt(); !closed && e.Origin != cost.AccrualCarried {
			out[e.UploadID] = true
		}
	}
	return out
}

// recordDeletionsWith records ds in mgr's budget store and says on w what
// they closed, and on errW which entries they left open that a reconcile must
// judge, and which budgets their early deletion took over.
func recordDeletionsWith(ctx context.Context, mgr *cost.Manager, w, errW io.Writer, ds []cost.AccrualDeletion) {
	reps := recordEach(ctx, mgr, errW, ds)
	printDeletions(w, errW, reps, "what was deleted", "the deleted uploads")
	printOverruns(errW, mgr.BudgetOverruns(earlyDeletionBookings(reps)), "the early deletion it booked")
}

// recordEach records each of ds in mgr's budget store, warning on errW of
// each it couldn't, and returns what those it could did.
func recordEach(ctx context.Context, mgr *cost.Manager, errW io.Writer, ds []cost.AccrualDeletion) []cost.DeletionReport {
	var reps []cost.DeletionReport
	for _, d := range ds {
		rep, err := mgr.RecordDeletion(ctx, d)
		if err != nil {
			warnUnrecordedDeletion(errW, err)
			continue
		}
		reps = append(reps, rep)
	}
	return reps
}

// printDeletions says on w what reps closed, of what (what was deleted),
// and on errW which entries of whose (the deleted uploads) they left open
// that a reconcile must judge.
func printDeletions(w, errW io.Writer, reps []cost.DeletionReport, what, whose string) {
	var closed int
	var early pricelist.Amount
	left := map[cost.DeletionCode]int{}
	for _, rep := range reps {
		closed += len(rep.Closed)
		for _, c := range rep.Closed {
			early = early.Plus(c.EarlyDeletion)
		}
		for _, s := range rep.Skipped {
			switch s.Code {
			case cost.DeletionElsewhere, cost.DeletionMeasured: // another copy's, or already as the deletion left it
			default:
				left[s.Code]++
			}
		}
	}
	if closed > 0 {
		msg := fmt.Sprintf("💰 Budget store: closed %d accrual %s of %s", closed, plural(closed, "entry", "entries"), what)
		if early.NetCost > 0 || early.ListCost > 0 {
			msg += fmt.Sprintf(", booking %s of early deletion (the rest of its storage class's minimum duration)", money(early))
		}
		_, _ = fmt.Fprintln(w, msg+".")
	}
	if n := sumValues(left); n > 0 {
		codes := make([]string, 0, len(left))
		for _, c := range slices.Sorted(maps.Keys(left)) {
			codes = append(codes, string(c))
		}
		_, _ = fmt.Fprintf(errW, "⚠️  Budget store: %d accrual %s of %s %s left open, since which one stands for "+
			"what was deleted can't be told (%s). They accrue until `cargoship budget reconcile --apply` finds the data gone.\n",
			n, plural(n, "entry", "entries"), whose, plural(n, "is", "are"), strings.Join(codes, ", "))
	}
}

// earlyDeletionBookings is the early deletion reps booked, by project, each
// at its deletion's time, which a budget's window holds or doesn't.
func earlyDeletionBookings(reps []cost.DeletionReport) []cost.Booking {
	var out []cost.Booking
	for _, rep := range reps {
		for _, c := range rep.Closed {
			out = append(out, cost.Booking{Project: c.Project, At: rep.At, Amount: c.EarlyDeletion})
		}
	}
	return out
}

// printOverruns warns on errW of each budget overs says what (the early
// deletion it booked) took, or left, over its cost limit. It refuses
// nothing: enforcement is #1475's.
func printOverruns(errW io.Writer, overs []cost.BudgetOverrun, what string) {
	for _, o := range overs {
		whose := fmt.Sprintf("project %q's cost budget", o.Project)
		if o.Project == "" {
			whose = "the global cost budget"
		}
		how := fmt.Sprintf("takes %s of %s over", whose, dollars(o.Limit))
		if !o.Crossed {
			how = fmt.Sprintf("adds to %s of %s, which was already over", whose, dollars(o.Limit))
		}
		msg := fmt.Sprintf("⚠️  Budget: %s (%s) %s: %s accrued in its window", what, money(o.Booked), how, money(o.Accrued))
		if c := windowCaveat(o.Project == "", o.Since); c != "" {
			msg += " (" + c + ")"
		}
		_, _ = fmt.Fprintln(errW, msg+". `cargoship budget status` shows it.")
	}
}

// money is a as cost output gives an amount: its net cost, which budgets
// count, with its list cost and savings beside it when contract pricing is
// configured or it has savings.
func money(a pricelist.Amount) string {
	digits := 2
	if math.Abs(a.NetCost) < 0.01 {
		digits = 6
	}
	return newListNetView(contractConfigured(), digits, a).text(a)
}

// plural is one when n is 1, else many.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// sumValues is the sum of m's values.
func sumValues[K comparable](m map[K]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

// confirmedKeys is the keys deleteKeyBatches confirmed deleted of keys,
// given what it returned: deleted, the count it deleted, and failed, the
// errors of the keys it didn't. It sends keys in order, and each key of a
// batch it finished is deleted or has an error, so they are the first
// deleted keys with none; a batch whose request failed outright, and every
// one after it, confirms nothing. #2035 review round 2, L2: failed may hold
// two errors of one key (unconfirmedCount), so its length isn't the number
// of keys it didn't delete, and deleted plus it overran the batches done.
func confirmedKeys(keys []string, deleted int, failed []s3types.Error) []string {
	refused := make(map[string]bool, len(failed))
	for _, e := range failed {
		refused[aws.ToString(e.Key)] = true
	}
	out := make([]string, 0, deleted)
	for _, k := range keys {
		if len(out) == deleted {
			break
		}
		if !refused[k] {
			out = append(out, k)
		}
	}
	return out
}
