package cmd

// What `delete`, `dataset prune`, `scuttle` and `ghostship scuttle
// --purge-data` delete of an upload is recorded in the budget store as closes
// of its accrual entries (#1473), so deleted data stops accruing. Each lists
// the upload's roots just before it deletes, and again after:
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
	"context"
	"fmt"
	"io"
	"maps"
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
// record.
func accrualDeletionOf(bucket string, u uploadAt, reason cost.CloseReason, before, after map[string]listedObject, confirmed map[string]bool) (cost.AccrualDeletion, bool) {
	d := cost.AccrualDeletion{UploadID: u.id, Location: cost.UploadLocation(bucket, u.prefix), Reason: reason}
	deleted := false
	classes := map[string]cost.DeletedClass{}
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
		}
	}
	left := map[string]cost.ListedClass{}
	for k, o := range after {
		if _, data := u.owns(k); data {
			l := left[o.class]
			l.Bytes += o.size
			l.Objects++
			left[o.class] = l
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
	d.Classes = classes
	return d, true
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

// listBeforeDeletion lists the roots of uploads in bucket, just before they
// are deleted, for a deletionRecord. It returns nil, recording nothing,
// when there is no budget store or nothing to record; and, with a warning on
// errW, when the listing fails.
func listBeforeDeletion(ctx context.Context, errW io.Writer, client s3.ListObjectsV2APIClient, bucket string, reason cost.CloseReason, uploads []uploadAt) *deletionRecord {
	if len(uploads) == 0 || !budgetStoreExists() {
		return nil
	}
	roots := rootsOf(uploads)
	before, err := listObjectsUnder(ctx, client, bucket, roots)
	if err != nil {
		warnUnrecordedDeletion(errW, err)
		return nil
	}
	return &deletionRecord{client: client, bucket: bucket, reason: reason, uploads: uploads, roots: roots, before: before}
}

// listBeforeSweep is listBeforeDeletion for a deletion of every object under
// prefix in bucket (a scuttle, a purge). Its uploads are those the budget
// store has open accrual entries of under prefix (uploadsUnder), and before
// is the deletion's own listing of prefix, or nil to list it here.
func listBeforeSweep(ctx context.Context, errW io.Writer, client s3.ListObjectsV2APIClient, bucket, prefix string,
	reason cost.CloseReason, before map[string]listedObject) *deletionRecord {
	if !budgetStoreExists() {
		return nil
	}
	mgr, err := loadCostManager(ctx)
	if err != nil {
		warnUnrecordedDeletion(errW, err)
		return nil
	}
	uploads := uploadsUnder(mgr.AccrualLedger(), bucket, prefix)
	if len(uploads) == 0 {
		return nil
	}
	if before == nil {
		if before, err = listObjectsUnder(ctx, client, bucket, []string{prefix}); err != nil {
			warnUnrecordedDeletion(errW, err)
			return nil
		}
	}
	return &deletionRecord{client: client, bucket: bucket, reason: reason, uploads: uploads, roots: []string{prefix}, before: before}
}

// uploadsUnder is the uploads l has open entries of recorded in bucket at
// prefix or under it, a whole path segment at a time (as scuttlePrefix
// matches): what a deletion of everything under prefix deletes. An entry
// with no location can't be placed; a later `budget reconcile` judges it.
func uploadsUnder(l cost.AccrualLedger, bucket, prefix string) []uploadAt {
	top := strings.Trim(prefix, "/")
	var out []uploadAt
	for _, e := range l.Entries {
		if e.Origin == cost.AccrualCarried {
			continue
		}
		if _, closed := e.ClosedAt(); closed {
			continue
		}
		b, p, err := parseS3URL(e.Location) // "" is no location: an error
		p = strings.Trim(p, "/")
		if err != nil || b != bucket || (top != "" && p != top && !strings.HasPrefix(p, top+"/")) {
			continue
		}
		if u := (uploadAt{prefix: p, id: e.UploadID}); !slices.Contains(out, u) {
			out = append(out, u)
		}
	}
	return out
}

// warnUnrecordedDeletion says on errW that a deletion isn't recorded in the
// budget store, and why.
func warnUnrecordedDeletion(errW io.Writer, err error) {
	_, _ = fmt.Fprintf(errW, "⚠️  The budget store doesn't record this deletion: %v. What it deletes accrues there until "+
		"`cargoship budget reconcile --apply` finds it gone.\n", err)
}

// record lists r's roots again, now that the deletion is done, and records
// what S3 confirmed deleted of each upload (confirmed, its keys), saying on
// w what it closed and on errW what it couldn't record.
func (r *deletionRecord) record(ctx context.Context, w, errW io.Writer, confirmed []string) {
	if r == nil || len(confirmed) == 0 {
		return
	}
	after, err := listObjectsUnder(ctx, r.client, r.bucket, r.roots)
	if err != nil {
		warnUnrecordedDeletion(errW, fmt.Errorf("listing what is left after it: %w", err))
		return
	}
	done := make(map[string]bool, len(confirmed))
	for _, k := range confirmed {
		done[k] = true
	}
	var ds []cost.AccrualDeletion
	for _, u := range r.uploads {
		if d, ok := accrualDeletionOf(r.bucket, u, r.reason, r.before, after, done); ok {
			ds = append(ds, d)
		}
	}
	recordDeletions(ctx, w, errW, ds)
}

// recordDeletions records ds in the budget store and says on w what they
// closed, and which entries they left open that a reconcile must judge.
func recordDeletions(ctx context.Context, w, errW io.Writer, ds []cost.AccrualDeletion) {
	if len(ds) == 0 {
		return
	}
	mgr, err := loadCostManager(ctx)
	if err != nil {
		warnUnrecordedDeletion(errW, err)
		return
	}
	var closed int
	var early pricelist.Amount
	left := map[cost.DeletionCode]int{}
	for _, d := range ds {
		rep, err := mgr.RecordDeletion(ctx, d)
		if err != nil {
			warnUnrecordedDeletion(errW, err)
			continue
		}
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
		msg := fmt.Sprintf("💰 Budget store: closed %d accrual %s of what was deleted", closed, plural(closed, "entry", "entries"))
		if early.ListCost > 0 {
			msg += fmt.Sprintf(", booking %s of early deletion (the rest of its storage class's minimum duration)", dollars(early.ListCost))
		}
		_, _ = fmt.Fprintln(w, msg+".")
	}
	if n := sumValues(left); n > 0 {
		codes := make([]string, 0, len(left))
		for _, c := range slices.Sorted(maps.Keys(left)) {
			codes = append(codes, string(c))
		}
		_, _ = fmt.Fprintf(errW, "⚠️  Budget store: %d accrual %s of the deleted uploads %s left open, since which one stands for "+
			"what was deleted can't be told (%s). They accrue until `cargoship budget reconcile --apply` finds the data gone.\n",
			n, plural(n, "entry", "entries"), plural(n, "is", "are"), strings.Join(codes, ", "))
	}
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
// keys S3 refused. Every batch it finished, in order, counts its deleted
// keys and its refused ones; a batch whose request failed outright, and
// every one after it, counts neither.
func confirmedKeys(keys []string, deleted int, failed []s3types.Error) []string {
	done := min(deleted+len(failed), len(keys))
	refused := make(map[string]bool, len(failed))
	for _, e := range failed {
		refused[aws.ToString(e.Key)] = true
	}
	out := make([]string, 0, deleted)
	for _, k := range keys[:done] {
		if !refused[k] {
			out = append(out, k)
		}
	}
	return out
}
