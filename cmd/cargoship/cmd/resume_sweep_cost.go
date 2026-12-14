package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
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
func recordResumeCost(ctx context.Context, warn io.Writer, mgr *cost.Manager, c completedCost, result *pipeline.Result) {
	swept := minimumDurationDeleted(result)
	if len(swept) == 0 || c.projectID == "" && !budgetStoreExists() {
		recordCompletedCost(ctx, warn, mgr, c)
		return
	}
	if mgr == nil {
		var err error
		if mgr, err = loadCostManager(ctx); err != nil {
			_, _ = fmt.Fprintf(warn, "⚠️  cost tracking skipped: %v\n", err)
			return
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
		if u.StoredBytes > 0 || fresh && t.Stored > 0 {
			d.DeletedBytes, d.RemainingBytes = t.Stored, u.StoredBytes
			u.StoredBytes += t.Stored
		} else {
			d.DeletedBytes, d.RemainingBytes, d.Raw = t.Bytes, u.SizeBytes, true
		}
		classes[string(class)] = d
		u.SizeBytes += t.Bytes
		u.Objects += t.Objects
		// #2198: the deleted objects' sizes aren't counted each, so the
		// class's small objects aren't known: it is billed on its average
		// object size.
		u.Small = nil
	}
	c.usage = usage
	if !recordCompletedCost(ctx, warn, mgr, c) {
		return
	}
	reps := recordEach(ctx, mgr, warn, []cost.AccrualDeletion{{UploadID: c.uploadID, Location: c.location,
		Reason: cost.CloseDelete, Classes: classes}})
	printDeletions(warn, warn, reps, "the objects the resume removed", "the resumed upload")
	printOverruns(warn, mgr.BudgetOverruns(earlyDeletionBookings(reps)), "the early deletion it booked")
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
