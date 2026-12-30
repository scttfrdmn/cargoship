package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// recordResumeCost is recordCompletedCost for a resume whose run returned
// result (#2043 review M1). S3 bills an object deleted from a class with a
// minimum storage duration for the rest of that duration. The resume's sweep
// deletes such objects, which a stopped run stored, and nothing booked that
// charge, so the budget recorded less than S3 bills. It is booked as
// `cargoship delete` books it: the record counts the objects the sweep
// deleted in such a class with the upload, and a deletion of them closes
// them, with the rest of the class's minimum (recordEach). That errs high:
// the minimum counts from the record, though S3 counts it from when the
// stopped run stored them. A swept class with nothing else of the upload in
// it is booked the same way, its deletion leaving nothing.
//
// #2049: so are the stored objects the resume left out of its manifest and
// deleted (deleteReplaced, Result.ReplacedDeleted): a chunk whose files it
// stored again, or a direct copy of a file the source no longer has. The
// record counted only what the manifest names, so they too were deleted with
// nothing booked.
//
// The deletion is given in what each class's entry accrues on: what S3
// stores where the class is measured, and its raw bytes, marked so
// (cost.DeletedClass.Raw), where it isn't, so the close leaves the entry on
// that basis, and a later reconcile books nothing deleted that wasn't
// (#2115 review).
//
// It returns what the record came to (costOutcome).
func recordResumeCost(ctx context.Context, warn io.Writer, mgr *cost.Manager, c completedCost, result *pipeline.Result) costOutcome {
	swept := minimumDurationDeleted(result)
	if len(swept) == 0 || c.projectID == "" && !budgetStoreExists() {
		return recordCompletedCost(ctx, warn, mgr, c)
	}
	// #2754 review, round 2: bounded, as recordCompletedCost's record is
	// (costRecordContexts).
	store, _, done := costRecordContexts(ctx)
	defer done()
	if mgr == nil {
		var err error
		if mgr, err = loadCostManager(store); err != nil {
			_, _ = fmt.Fprintf(warn, "⚠️  cost tracking skipped: %v\n", err)
			c.outOfTime(store) // #2991
			return costFailed
		}
	}
	usage := slices.Clone(c.usage)
	if len(usage) == 0 {
		usage = []cost.ClassUsage{{StorageClass: cargoconfig.StorageClass(c.storageClass), SizeBytes: c.bytes, StoredBytes: c.stored,
			Objects: c.objects}}
	}
	classes := make(map[string]cost.DeletedClass, len(swept))
	for _, class := range slices.Sorted(maps.Keys(swept)) {
		t := swept[class]
		i := slices.IndexFunc(usage, func(u cost.ClassUsage) bool { return string(u.StorageClass) == string(class) })
		fresh := i < 0
		if fresh {
			usage = append(usage, cost.ClassUsage{StorageClass: cargoconfig.StorageClass(class)})
			i = len(usage) - 1
		}
		u := &usage[i]
		// The entry accrues on its stored bytes when they were measured
		// (AccrualEntry.PricedBytes), so what is deleted, and what is left,
		// is given in them then, and on its raw bytes otherwise.
		//
		// #2110 item 3: what was deleted was added to them, and closed, at
		// its raw bytes, which for a chunk deleteReplaced deleted is its
		// files' bytes: 4096 B of a chunk S3 stores 200 B of was closed, and
		// charged early deletion. What S3 stores of it is now (t.Stored),
		// even where that is an estimate, which errs only in that object's
		// early deletion: it is closed whatever it is. A class that only
		// what was deleted is in is measured by it.
		//
		// #2115 review: a raw class's close was read as a listing's, as any
		// partial close was, so the entry was measured on its raw remainder,
		// and the next reconcile booked the gap to what S3 stores as
		// deleted, early deletion with it. Its close is in raw bytes now
		// (DeletedClass.Raw), which leaves it raw. So was a measured class
		// whose deletion was an estimate, which this recorded raw.
		d := cost.DeletedClass{DeletedObjects: t.Objects, RemainingObjects: u.Objects}
		measured := u.StoredBytes > 0 || fresh && t.Stored > 0
		if measured {
			d.DeletedBytes, d.RemainingBytes = t.Stored, u.StoredBytes
			u.StoredBytes += t.Stored
		} else {
			d.DeletedBytes, d.RemainingBytes, d.Raw = t.Bytes, u.SizeBytes, true
		}
		classes[string(class)] = d
		u.SizeBytes += t.Bytes
		u.Objects += t.Objects
		// #2275: with the small objects of what was deleted, so each object
		// is billed at its class's minimum, and its early deletion too
		// (plusDeleted). #2198 billed the class on its average object size,
		// as the deleted objects weren't sized one by one.
		u.Small = plusDeleted(u.Small, fresh, measured, result.DeletedSmallIn(class))
	}
	// #2989 review, round 4: the deletion is booked within the record,
	// before it marks c's hold (completedCost.swept).
	c.usage = usage
	c.swept = []cost.AccrualDeletion{{UploadID: c.uploadID, Location: c.location, Reason: cost.CloseDelete, Classes: classes}}
	return recordCompletedCost(ctx, warn, mgr, c)
}

// plusDeleted is the small objects of a class a resume's record counts what
// the run deleted in (recordResumeCost, #2275): own, the class's own, and
// deleted, those of what it deleted (pipeline.Result.DeletedSmallIn). fresh
// is a class with nothing else in it, and measured one priced on what S3
// stores, which the deleted objects' sizes are of. nil, so the class is
// billed on its average object size, where either isn't known, or the class
// is priced on its raw bytes.
func plusDeleted(own *pricingfallback.SmallObjects, fresh, measured bool,
	deleted *pricingfallback.SmallObjects) *pricingfallback.SmallObjects {
	switch {
	case !measured || deleted == nil || !fresh && own == nil:
		return nil
	case fresh:
		s := *deleted
		return &s
	}
	return &pricingfallback.SmallObjects{Objects: own.Objects + deleted.Objects, Bytes: own.Bytes + deleted.Bytes}
}

// resumedRun is what a resume's record of its whole upload knows of what
// the upload's interrupted runs stored before it (#2199): when the first of
// them started, what the upload's local resume state says they stored, and
// the resumed run's result, which counts what the resume found stored. S3
// has billed that data since those runs. Recorded from the resume's time,
// its storage from the interruption to the resume was never booked.
type resumedRun struct {
	// since is when the upload's first run started: its state's StartTime,
	// or, with no state, its partial manifest's CreatedAt; zero when neither
	// says. A record makes it no later than when its gate counted that
	// data from (BudgetHold.StoredBefore, #3011 review, round 2).
	since  time.Time
	state  *resume.UploadState // nil when the upload has none here
	result *pipeline.Result
	// whole is set for an upload a resume found completed, which nothing
	// recorded (recordFoundCompleted): runs before it stored all of it.
	whole bool
}

// resumedRunOf is the resumedRun of the run that resumed the upload of
// state and returned result; nil when state is nil, a run that resumed
// nothing. One whose state doesn't say when it started has no since: its
// record books what the interrupted runs stored from when its gate counted
// it, the reservation they left (recordCompletedCost, #3011 review, round
// 2), and none of it before its own run without one.
func resumedRunOf(state *resume.UploadState, result *pipeline.Result) *resumedRun {
	if state == nil {
		return nil
	}
	return &resumedRun{since: state.StartTime, state: state, result: result}
}

// from is r, its record's, with since no later than when hold's gate
// counted what the interrupted runs stored from (BudgetHold.StoredBefore):
// the reservation their run left, which hold's replaced and inherited the
// time of, or the state's start. Its record books that data from then, so
// the window's total doesn't drop as the record releases hold's
// reservation: from the state's start alone, a pipeline's start after its
// gate, or not at all with no start saved, it did, which erred low (#3011
// review, round 2). A nil r is nil.
func (r *resumedRun) from(hold *cost.BudgetHold) *resumedRun {
	if r == nil {
		return nil
	}
	if s := hold.StoredBefore(); !s.IsZero() && (r.since.IsZero() || s.Before(r.since)) {
		c := *r
		c.since = s
		return &c
	}
	return r
}

// usage is usage, the classes r's record books, each with what of it the
// interrupted runs stored (of), where it sets none. A nil r is a record of
// no resume, and gives usage as it is.
func (r *resumedRun) usage(usage []cost.ClassUsage) []cost.ClassUsage {
	if r == nil {
		return usage
	}
	out := slices.Clone(usage)
	for i := range out {
		if out[i].Resumed == nil {
			out[i].Resumed = r.of(out[i])
		}
	}
	return out
}

// of is what of u, a class r's record books, the interrupted runs stored,
// since the upload's first run started (since), in what u is priced on:
// what S3 stores where u's StoredBytes are given, its raw bytes otherwise.
// nil when they stored none of it.
//   - A chunked upload's is what the resume found stored in u's class
//     (pipeline.Result.ResumedByClass): the chunks it skipped, at what S3
//     stores of each, and what it left out of its manifest and couldn't
//     delete.
//   - A direct upload's files are what its state records the runs stored
//     (CompletedBytes, CompletedFiles): S3 stores each file as it is.
//     Under --auto-tier they are given to each class, which books no more
//     of them than its own size (cost.ResumedUsage), erring high.
//   - What the resume's sweep deleted, and the chunks a chunked upload's
//     resume stored again and deleted, were stored by those runs too.
//   - An upload a resume found completed (whole) was stored whole by them.
//
// Each errs high by what a run after the first stored, which it books from
// the first's start.
func (r *resumedRun) of(u cost.ClassUsage) *cost.ResumedUsage {
	if r == nil || r.since.IsZero() {
		return nil
	}
	bytes, objects := u.SizeBytes, u.Objects
	if u.StoredBytes > 0 {
		bytes = u.StoredBytes
	}
	if !r.whole {
		class := types.StorageClass(u.StorageClass)
		res := r.result
		if res == nil {
			res = &pipeline.Result{DirectUpload: true} // what the state records, alone
		}
		var t pipeline.ClassTotal
		if res.DirectUpload {
			// The files the resume found stored are the state's, which
			// count those it left out of its manifest, and deleted or
			// couldn't, too.
			t = sumClassTotals(class, res.Swept.ByClass)
			if st := r.state; st != nil {
				done := max(st.CompletedBytes, 0)
				t.Bytes, t.Stored, t.Objects = t.Bytes+done, t.Stored+done, t.Objects+max(st.CompletedFiles, 0)
			}
		} else {
			t = sumClassTotals(class, res.ResumedByClass, res.Swept.ByClass, res.ReplacedDeleted)
		}
		bytes, objects = t.Bytes, t.Objects
		if u.StoredBytes > 0 {
			bytes = t.Stored
		}
	}
	if bytes <= 0 {
		return nil
	}
	return &cost.ResumedUsage{Since: r.since, Bytes: bytes, Objects: objects}
}

// sumClassTotals is class's total in each of by, summed.
func sumClassTotals(class types.StorageClass, by ...map[types.StorageClass]pipeline.ClassTotal) pipeline.ClassTotal {
	var sum pipeline.ClassTotal
	for _, m := range by {
		t := m[class]
		sum.Bytes += t.Bytes
		sum.Stored += t.Stored
		sum.Objects += t.Objects
	}
	return sum
}

// minimumDurationDeleted is what result's run deleted in each class with a
// minimum storage duration (pricingfallback.MinStorageDays): what its sweep
// deleted, and what it left out of its manifest and deleted (#2049), with
// what S3 stored of them (#2110 item 3).
func minimumDurationDeleted(result *pipeline.Result) map[types.StorageClass]pipeline.ClassTotal {
	if result == nil {
		return nil
	}
	var out map[types.StorageClass]pipeline.ClassTotal
	for _, by := range []map[types.StorageClass]pipeline.ClassTotal{result.Swept.ByClass, result.ReplacedDeleted} {
		for class, t := range by {
			if pricingfallback.MinStorageDays(cargoconfig.StorageClass(class)) <= 0 || t.Bytes <= 0 && t.Objects <= 0 {
				continue
			}
			if out == nil {
				out = make(map[types.StorageClass]pipeline.ClassTotal, 1)
			}
			sum := out[class]
			sum.Bytes += t.Bytes
			sum.Stored += t.Stored
			sum.Objects += t.Objects
			out[class] = sum
		}
	}
	return out
}
