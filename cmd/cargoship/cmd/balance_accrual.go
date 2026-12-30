package cmd

// What `balance --execute` does to an upload is recorded in the budget store
// once the manifest naming its new chunks is stored (#1473): the new chunks
// open an accrual entry of their own, a cohort of the upload's data named by
// their chunk IDs, at the current price with a fresh minimum storage duration
// and the balance's requests; and the chunks it vacated close against the
// cohort each is in, as a deletion (deletion_accrual.go). A balance whose
// manifest isn't stored records nothing: its chunks, if any are left, are
// counted in the upload's own entry by `budget reconcile`, which reports
// them. It is recorded only when a budget store exists, and best-effort, as
// recording an upload is.

import (
	"context"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// requestCounter counts the S3 requests a client sends, by the tier S3
// bills each at, and the class of the object each touches: an upload's
// manifests are STANDARD whatever its data's class.
type requestCounter struct {
	mu   sync.Mutex
	reqs cost.AccrualRequests
	// first is when it first counted a request that stores data
	// (firstStored, #3083).
	first time.Time
}

// countRequests returns client, counting each request it sends in c.
func countRequests(client *s3.Client, c *requestCounter) *s3.Client {
	return s3.New(client.Options(), func(o *s3.Options) {
		o.APIOptions = append(slices.Clone(o.APIOptions), c.register)
	})
}

// register adds c's count to a request's stack: once a call, not once an
// attempt, so a retried request is counted once (which errs low by S3's
// billing of the failed attempts it bills).
func (c *requestCounter) register(stack *middleware.Stack) error {
	return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("CargoShipCountRequests",
		func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			c.count(awsmiddleware.GetOperationName(ctx), objectKeyOf(in.Parameters))
			return next.HandleInitialize(ctx, in)
		}), middleware.After)
}

// count counts one request of op of the object at key ("" for none), as S3
// bills it: DELETE and an abort are free, a LIST is at the PUT tier of
// STANDARD, a PUT, COPY or POST at the PUT tier of the class written, and
// the rest (GET, HEAD) at the GET tier of the class read. A manifest's is at
// STANDARD's (StandardPuts, StandardGets); any other object's, the data's.
func (c *requestCounter) count(op, key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	standard := storedInStandard(key)
	switch op {
	case "DeleteObject", "DeleteObjects", "AbortMultipartUpload":
	case "ListObjectsV2", "ListObjects", "ListObjectVersions", "ListMultipartUploads", "ListParts":
		c.reqs.Lists++
	case "PutObject", "CopyObject", "CreateMultipartUpload", "UploadPart", "UploadPartCopy",
		"CompleteMultipartUpload", "PutObjectTagging", "PutObjectAcl", "RestoreObject":
		if standard {
			c.reqs.StandardPuts++
		} else {
			c.reqs.Puts++
			if c.first.IsZero() && storesData(op) {
				c.first = time.Now() // #3083: S3 bills the data from about now
			}
		}
	default:
		if standard {
			c.reqs.StandardGets++
		} else {
			c.reqs.Gets++
		}
	}
}

// objectKeyOf is the object key a request's input names, or "" for one that
// names none (a LIST, a DeleteObjects) or an input it doesn't know, whose
// request is then counted at the data's class, which errs high.
func objectKeyOf(params any) string {
	var key *string
	switch in := params.(type) {
	case *s3.GetObjectInput:
		key = in.Key
	case *s3.HeadObjectInput:
		key = in.Key
	case *s3.GetObjectAttributesInput:
		key = in.Key
	case *s3.GetObjectTaggingInput:
		key = in.Key
	case *s3.PutObjectInput:
		key = in.Key
	case *s3.CopyObjectInput:
		key = in.Key
	case *s3.CreateMultipartUploadInput:
		key = in.Key
	case *s3.UploadPartInput:
		key = in.Key
	case *s3.UploadPartCopyInput:
		key = in.Key
	case *s3.CompleteMultipartUploadInput:
		key = in.Key
	case *s3.PutObjectTaggingInput:
		key = in.Key
	case *s3.PutObjectAclInput:
		key = in.Key
	case *s3.RestoreObjectInput:
		key = in.Key
	}
	return aws.ToString(key)
}

// storedInStandard reports whether key is an object an upload stores in
// STANDARD whatever its data's class: a manifest, a partial manifest or a
// compaction backup, its control objects.
func storedInStandard(key string) bool {
	if key == "" {
		return false
	}
	name := path.Base(key)
	return isFinalManifestName(name) || isUploadControlObject(name)
}

// storesData reports whether op is a request that stores an object, or a
// part of one, which S3 bills from when it is stored: not a tag, an ACL, a
// restore, or the completion of a multipart upload whose parts are stored
// already.
func storesData(op string) bool {
	switch op {
	case "PutObject", "CopyObject", "CreateMultipartUpload", "UploadPart", "UploadPartCopy":
		return true
	}
	return false
}

// firstStored is when c first counted a request that stores data, not a
// manifest, on this host's clock: a balance's first new chunk, which S3
// bills from about then, before the balance is recorded (#3083). Zero for
// none, and for a nil c.
func (c *requestCounter) firstStored() time.Time {
	if c == nil {
		return time.Time{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.first
}

// requests is what c has counted; nil counts nothing.
func (c *requestCounter) requests() cost.AccrualRequests {
	if c == nil {
		return cost.AccrualRequests{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reqs
}

// rebalanceRecord records in the budget store what a balance of an upload
// did, from a listing of its roots made once its manifest is stored, before
// it deletes the chunks it vacated. A nil rebalanceRecord records nothing.
type rebalanceRecord struct {
	client  s3.ListObjectsV2APIClient
	bucket  string
	upload  uploadAt
	roots   []string
	newKeys []string
	sources []pipeline.SourceChunk
	counter *requestCounter
	region  string
	// others is the other uploads the chunks it vacates are objects of: a
	// compacted version's manifest names its former ancestors' chunks
	// (#1941 review, F2).
	others []uploadAt
	// before is the listing before the vacated chunks are deleted; nil when
	// it deletes none, or the listing failed.
	before map[string]listedObject
}

// listBeforeRebalance starts the record of a balance of u in bucket whose
// manifest naming newKeys is stored: when it will delete vacated chunks
// (vacating), it lists first the roots of u and of every other upload they
// are objects of (withUploadsOf). It returns nil, recording nothing, when
// there is no budget store or no new chunk.
func listBeforeRebalance(ctx context.Context, errW io.Writer, client *s3.Client, bucket string, u uploadAt,
	result *pipeline.RebalanceResult, counter *requestCounter, vacating bool) *rebalanceRecord {
	if len(result.NewChunkKeys) == 0 || !budgetStoreExists() {
		return nil
	}
	uploads := withUploadsOf([]uploadAt{u}, nil)
	if vacating {
		uploads = withUploadsOf(uploads, result.ObsoleteChunkKeys)
	}
	r := &rebalanceRecord{client: client, bucket: bucket, upload: uploads[0], roots: rootsOf(uploads), others: uploads[1:],
		newKeys: result.NewChunkKeys, sources: result.SourceChunks, counter: counter, region: client.Options().Region}
	if vacating {
		before, err := listObjectsUnder(ctx, client, bucket, r.roots)
		if err != nil {
			warnUnrecordedDeletion(errW, err)
		}
		r.before = before
	}
	return r
}

// record lists r's uploads again, now that the balance is done, and records
// it: the new chunks, and what S3 confirmed deleted of the chunks it vacated
// (confirmed, their keys). It says on w what it recorded, and on errW what it
// couldn't and which budgets what it booked took over.
func (r *rebalanceRecord) record(ctx context.Context, w, errW io.Writer, confirmed []string) {
	if r == nil {
		return
	}
	after, err := listObjectsUnder(ctx, r.client, r.bucket, r.roots)
	if err != nil {
		warnUnrecordedBalance(errW, fmt.Errorf("listing the upload after it: %w", err))
		return
	}
	mgr, err := loadCostManager(ctx)
	if err != nil {
		warnUnrecordedBalance(errW, err)
		return
	}
	others := r.othersVacated(mgr.AccrualLedger(), after, confirmed)
	rb, why := r.rebalanceOf(after, confirmed)
	if why != "" {
		warnUnrecordedBalance(errW, fmt.Errorf("%s", why))
		if rb.Vacated != nil {
			others = append([]cost.AccrualDeletion{*rb.Vacated}, others...)
		}
		recordDeletionsWith(ctx, mgr, w, errW, others)
		return
	}
	rep, err := mgr.RecordRebalance(ctx, rb)
	if err != nil {
		warnUnrecordedBalance(errW, err)
		return
	}
	vacated := recordEach(ctx, mgr, errW, others)
	if rep.Vacated != nil {
		vacated = append([]cost.DeletionReport{*rep.Vacated}, vacated...)
	}
	printRebalance(w, errW, rep, vacated)
	bookings := earlyDeletionBookings(vacated)
	if o := rep.Opened; o != nil {
		bookings = append(bookings, cost.Booking{Project: o.Project, At: rep.At, Amount: o.OneTime})
	}
	printOverruns(errW, mgr.BudgetOverruns(bookings), "the early deletion and requests it booked")
}

// othersVacated is what S3 confirmed deleted of the chunks r's balance
// vacated (confirmed, their keys) that are other uploads' objects, of each l
// has an open entry of, from after, the listing after it.
func (r *rebalanceRecord) othersVacated(l cost.AccrualLedger, after map[string]listedObject, confirmed []string) []cost.AccrualDeletion {
	if r.before == nil || len(confirmed) == 0 || len(r.others) == 0 {
		return nil
	}
	done := make(map[string]bool, len(confirmed))
	for _, k := range confirmed {
		done[k] = true
	}
	tracked := uploadsWithOpenEntries(l)
	owners := newUploadOwners(tracked, r.before, after).withLocated(locatedOpenEntries(l, r.bucket)) // #2687
	before, left := byUpload(r.before, owners), byUpload(after, owners)
	var ds []cost.AccrualDeletion
	for _, u := range r.others {
		if !tracked[u.id] {
			continue
		}
		if d, ok := accrualDeletionOf(r.bucket, u, cost.CloseRebalance, before[u], left[u], done, nil); ok {
			ds = append(ds, d)
		}
	}
	return ds
}

// rebalanceOf is what r's balance did, from the listing after it: its new
// chunks, and its deletion of the chunks it vacated of its own upload. why
// says why the new chunks can't be recorded, with the deletion all the same.
func (r *rebalanceRecord) rebalanceOf(after map[string]listedObject, confirmed []string) (rb cost.AccrualRebalance, why string) {
	rb = cost.AccrualRebalance{UploadID: r.upload.id, Location: cost.UploadLocation(r.bucket, r.upload.prefix), Region: r.region}
	if r.before != nil && len(confirmed) > 0 {
		done := make(map[string]bool, len(confirmed))
		for _, k := range confirmed {
			done[k] = true
		}
		if d, ok := accrualDeletionOf(r.bucket, r.upload, cost.CloseRebalance, r.before, after, done, nil); ok {
			rb.Vacated = &d
		}
	}
	classes := map[string]bool{}
	first := true
	var small pricingfallback.SmallObjects // #2608: each chunk billed as S3 bills it
	for _, k := range r.newKeys {
		id, ok := r.upload.balanceChunk(k)
		if !ok {
			return rb, fmt.Sprintf("new chunk %q isn't named as a balance's chunk is", k)
		}
		if first || id < rb.Chunks.From {
			rb.Chunks.From = id
		}
		if first || id > rb.Chunks.To {
			rb.Chunks.To = id
		}
		first = false
		if o, stored := after[k]; stored {
			classes[o.class] = true
			rb.Class = o.class
			rb.Bytes += o.size
			rb.Objects++
			small.Add(o.size)
		}
	}
	rb.Small = &small
	switch {
	case rb.Objects == 0:
		return rb, "the listing after it finds none of its new chunks"
	case len(classes) > 1:
		return rb, fmt.Sprintf("its new chunks are listed in more than one storage class (%v)", slices.Sorted(maps.Keys(classes)))
	}
	rb.Requests = r.counter.requests()
	rb.StoredFrom = r.counter.firstStored() // #3083
	for _, s := range r.sources {
		rb.Requests.RetrievedBytes += s.Size
	}
	return rb, ""
}

// printRebalance says on w what rep recorded, with vacated, what the chunks
// it vacated closed (its own upload's first), and on errW what it couldn't.
func printRebalance(w, errW io.Writer, rep cost.RebalanceReport, vacated []cost.DeletionReport) {
	if o := rep.Opened; o != nil {
		msg := fmt.Sprintf("💰 Budget store: opened an accrual entry for the %d new %s (%s in %s, %s)", o.Objects,
			plural(int(o.Objects), "chunk", "chunks"), formatBytes(o.Bytes), o.Class, o.Chunks)
		if o.MinDays > 0 {
			msg += fmt.Sprintf(", whose %d-day minimum storage duration starts now", o.MinDays)
		}
		_, _ = fmt.Fprintf(w, "%s, booking %s of the balance's requests.\n", msg, money(o.OneTime))
	}
	if rep.NotOpened != "" {
		_, _ = fmt.Fprintf(errW, "⚠️  Budget store: the new chunks aren't recorded: %s. `cargoship budget reconcile` "+
			"reports them, and --adopt opens them.\n", rep.NotOpened)
	}
	printDeletions(w, errW, vacated, "the chunks it vacated", "the balanced upload")
}

// warnUnrecordedBalance says on errW that a balance isn't recorded in the
// budget store, and why.
func warnUnrecordedBalance(errW io.Writer, err error) {
	_, _ = fmt.Fprintf(errW, "⚠️  The budget store doesn't record this balance: %v. `cargoship budget reconcile --apply` "+
		"corrects the ledger to what is stored.\n", err)
}
