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
		if i < 0 {
			usage = append(usage, cost.ClassUsage{StorageClass: cargoconfig.StorageClass(class)})
			i = len(usage) - 1
		}
		// The entry accrues on its stored bytes when they were measured
		// (AccrualEntry.PricedBytes), so what is left is given in them then.
		remaining := usage[i].SizeBytes
		if usage[i].StoredBytes > 0 {
			remaining = usage[i].StoredBytes
			usage[i].StoredBytes += t.Bytes
		}
		classes[string(class)] = cost.DeletedClass{DeletedBytes: t.Bytes, DeletedObjects: t.Objects,
			RemainingBytes: remaining, RemainingObjects: usage[i].Objects}
		usage[i].SizeBytes += t.Bytes
		usage[i].Objects += t.Objects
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
// deleted, and what it left out of its manifest and deleted (#2049).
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
			sum.Objects += t.Objects
			out[class] = sum
		}
	}
	return out
}
