package cmd

// #2136: a direct upload before #2052 to s3://b/x//y stored its manifest at
// x//y/uploads/<id>/ and its files under the prefix as path.Join cleaned
// it, at x/y/uploads/<id>/files/…. A deletion that removes the manifest and
// leaves files there (a prune that kept the files another version names,
// or one S3 refused a file of, or a scuttle of x//y, #2135) keeps the
// upload's entry open on them. But nothing named them then: a reconcile of
// s3://b/x//y found no manifest of the upload, so none of it, and closed its
// entry as gone while S3 bills them, which errs low.

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// holdCleanedRoots judges, of open, the uploads of the entries recorded open
// at prefix in bucket, each whose final manifest uploads, the listing there
// (listReconcileLocation), doesn't hold, when prefix is one path.Join
// changes. It lists the upload's root under the prefix cleaned, as
// addCleanedFiles does an upload's it reads the manifest of (#2137), one
// page of it at most. When that root holds objects, or S3 denies listing it,
// the upload is held unmeasured, with a reason naming the root, and none of
// it counted (ListedUpload.Unmeasured): with no manifest, which of them are
// its own can't be told, and a count without them would book them as
// deleted, so its entries stay open as they are (ReconcileManifestOnly).
// That includes a root that holds a manifest, the upload's stored at the
// prefix cleaned, whose ID and paths a manifest under prefix could claim
// (#2088 review, H1), which errs high, as addCleanedFiles does. An empty
// root leaves the upload as the listing has it, gone when it has none. So
// an entry held is closed by the first reconcile after the objects there are
// deleted. missing is S3 answering that the bucket doesn't exist; any other
// failure is an error.
func holdCleanedRoots(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix string, open []string,
	uploads map[string]cost.ListedUpload) (missing bool, err error) {
	cleaned := manifest.CleanedPrefix(prefix)
	if cleaned == "" {
		return false, nil
	}
	location := cost.UploadLocation(bucket, prefix)
	for _, id := range open {
		if uploads[id].Manifest || !manifest.IsUploadIDSegment(id) {
			continue
		}
		root := "s3://" + bucket + "/" + manifest.UploadKey(cleaned, id, "")
		pages := newObjectPages(c, bucket, manifest.UploadKey(cleaned, id, ""))
		first, err := pages.firstObjects(ctx)
		var why string
		switch {
		case isAccessDenied(err):
			why = fmt.Sprintf("S3 denied listing its root under the prefix cleaned, %q (%v)", root, err)
		case err != nil:
			return false, err
		case pages.missing:
			return true, nil
		case len(first) == 0:
			continue // none of it there: the listing has all of it
		default:
			why = fmt.Sprintf("its root under the prefix cleaned, %q, holds objects, which may be files of it a direct upload "+
				"before v0.52.0 stored there, or another upload's stored at %q", root, cost.UploadLocation(bucket, cleaned))
		}
		u := uploads[id]
		u.Data, u.Rebalance = nil, nil
		u.Unmeasured = fmt.Sprintf("no manifest of it is stored under %q to name its files, and %s: reconcile counts none of its data, "+
			"since a count without them would book them as deleted", location, why)
		uploads[id] = u
	}
	return false, nil
}
