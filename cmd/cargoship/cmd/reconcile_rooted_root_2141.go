package cmd

// #2141, section 3: a release before v0.44.0 stored an upload to s3://b//p
// under /p/uploads/<id>/ (its sync, of s3://b//p/, under /p//uploads/<id>/,
// #2545; a direct upload's files to s3://b//x//y under /x/y/uploads/<id>/,
// where path.Join put them, #2143), and a v0.44.0–v0.51.1 resume of its
// state stored the data there and the manifest under p/uploads/<id>/. Once
// that manifest is gone, deleted by hand or by a scuttle of p, a reconcile of
// s3://b/p found nothing of the upload, and closed its entry as gone, while
// S3 bills what is under the rooted root, which errs low. No reconcile
// listing looked there.

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// holdRootedRoots judges, of open, the uploads of the entries recorded open
// at prefix in bucket, each the listing there (listReconcileLocationCounting)
// found no final manifest of, and holdCleanedRoots didn't hold, that may have
// data under its rooted roots (rooted). It lists the first object of each
// rooted root of the upload (reconcileRootedRoots). When one holds objects,
// or S3 denies listing one, the upload is held unmeasured, with a reason that
// names the root, and none of it counted (ListedUpload.Unmeasured): with no
// manifest, which of them are its own can't be told, and a count without them
// would book them as deleted, so its entries stay open as they are
// (ReconcileManifestOnly), as holdCleanedRoots holds one for its root under
// the prefix cleaned. Roots that are all empty leave the upload as the listing
// has it, gone, so an entry held is closed by the first reconcile after the
// objects there are deleted. missing is S3 answering that the bucket doesn't
// exist; any other failure is an error.
func holdRootedRoots(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix string, open []string, rooted func(id string) bool,
	uploads map[string]cost.ListedUpload) (missing bool, err error) {
	location := cost.UploadLocation(bucket, prefix)
	for _, id := range open {
		if u := uploads[id]; u.Manifest || u.Unmeasured != "" || !manifest.IsUploadIDSegment(id) || !rooted(id) {
			continue
		}
		why, missing, err := whyHeldAtRootedRoots(ctx, c, bucket, prefix, id, location)
		switch {
		case err != nil:
			return false, err
		case missing:
			return true, nil
		case why == "":
			continue
		}
		u := uploads[id]
		u.Data, u.Rebalance, u.Small = nil, nil, nil // #2275: Small counts Data's classes
		u.Unmeasured = why
		uploads[id] = u
	}
	return false, nil
}

// reconcileRootedRoots is the rooted roots of upload id at prefix: where a
// release before v0.44.0 stored its objects for s3://b//p (/p/uploads/<id>/)
// and s3://b//p/ (/p//uploads/<id>/), then, when path.Join changes p, where it
// stored a direct upload's files (/x/y/uploads/<id>/ for x//y). None at a
// bucket's root.
func reconcileRootedRoots(prefix, id string) []string {
	var roots []string
	for _, base := range manifest.RootedUploadsPrefixes(prefix) {
		roots = append(roots, base+id+"/")
	}
	if len(roots) > 0 {
		if r := manifest.RootedCleanedRoot("/"+manifest.NormalizePrefix(prefix), id); r != "" && !slices.Contains(roots, r) {
			roots = append(roots, r)
		}
	}
	return roots
}

// whyHeldAtRootedRoots is why upload id, with an entry open at location
// (prefix in bucket) and no manifest there, is held (holdRootedRoots), or ""
// when it isn't: each of its rooted roots is empty. A root that holds objects
// holds it. When none does, a root S3 denies listing holds it too, with what
// to do: grant the listing, or close the entry by hand once nothing of the
// upload is stored there, since until one of them the hold stays.
func whyHeldAtRootedRoots(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, id, location string) (why string,
	missing bool, err error) {
	var denied, deniedRoot string
	for _, root := range reconcileRootedRoots(prefix, id) {
		where := "s3://" + bucket + "/" + root
		out, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root),
			MaxKeys: aws.Int32(1)})
		switch {
		case isAccessDenied(err):
			if denied == "" {
				denied, deniedRoot = fmt.Sprintf("S3 denied listing %q, %s (%v), so whether objects of it are stored there "+
					"can't be told", where, rootedRootStoredAt(bucket, prefix, root), err), root
			}
			continue
		case isNoSuchBucket(err):
			return "", true, nil
		case err != nil:
			return "", false, fmt.Errorf("list %q, where a release before v0.52.0 may have stored upload %q's objects: %w",
				where, id, err)
		case len(out.Contents) == 0:
			continue
		}
		return fmt.Sprintf("no manifest of it is stored under %q to name its objects, and %q, %s, holds objects: reconcile "+
			"counts none of its data, since a count without them would book them as deleted", location, where,
			rootedRootStoredAt(bucket, prefix, root)), false, nil
	}
	if denied == "" {
		return "", false, nil
	}
	return fmt.Sprintf("no manifest of it is stored under %q to name its objects, and %s: reconcile counts none of its data, "+
		"since a count without them would book them as deleted. It holds the entry until that listing succeeds: allow "+
		"s3:ListBucket on bucket %q for the prefix %q, or, once nothing of the upload is stored there, close the entry by "+
		"hand with `cargoship budget entry close <project-id> --upload %s --location %s --class <class> --at <time> --apply`",
		location, denied, bucket, deniedRoot, shellArg(id), shellArg(location)), false, nil
}

// rootedRootStoredAt says where root, a rooted root of an upload with an
// entry at prefix in bucket (reconcileRootedRoots), is: where a release
// before v0.52.0 stored an upload to s3://b//p or s3://b//p/
// (rootedStoredAt), or a direct upload's files for s3://b//x//y, under the
// prefix with its // or . or .. collapsed (#2143).
func rootedRootStoredAt(bucket, prefix, root string) string {
	rooted := "/" + manifest.NormalizePrefix(prefix)
	for _, base := range manifest.RootedUploadsPrefixes(prefix) {
		if strings.HasPrefix(root, base) {
			return "where " + rootedStoredAt(bucket, prefix, root)
		}
	}
	return fmt.Sprintf("where a release before v0.52.0 stored a direct upload's files for s3://%s/%s, under the prefix "+
		"with its // or . or .. collapsed", bucket, rooted)
}

// rootedEntries returns, for the open entries recorded at location in l,
// whether reconcile lists the rooted roots of an upload that has one
// (holdRootedRoots): when any of them may stand for data a release before
// v0.52.0 stored under them. The accrual ledger is new in v0.52.0, which
// stores no upload under a rooted root: its upload, sync and create keep
// the prefix normalized, and a resume refuses a state that records "/p"
// (#2132). So an entry the storing command recorded with its data
// (AccrualFromRecord), or that `balance --execute` opened for the chunks it
// wrote, under the normalized prefix (AccrualRebalanced), stands for none,
// unless its location keeps the rooted spelling (cost.IsRootedLocation), as
// the record of a version found stored (#1934) does for one whose manifest
// records "/p" (recordFoundCompleted). Every other origin may, and one this
// build doesn't know does: an entry adopted from a release before v0.52.0, a
// reconcile's, a change by hand, and a project's carried totals. An upload
// none of whose entries are found at location, as ReconcileOpenUploads
// counts them, is listed too.
func rootedEntries(l cost.AccrualLedger, location string) func(id string) bool {
	want := canonicalReconcileLocation(location)
	seen, stored := map[string]bool{}, map[string]bool{}
	for _, e := range l.Entries {
		if e.UploadID == "" || want == "" || canonicalReconcileLocation(e.Location) != want {
			continue
		}
		if _, closed := e.ClosedAt(); closed {
			continue
		}
		safe := (e.Origin == cost.AccrualFromRecord || e.Origin == cost.AccrualRebalanced) && !cost.IsRootedLocation(e.Location)
		if !seen[e.UploadID] {
			seen[e.UploadID], stored[e.UploadID] = true, safe
		} else if !safe {
			stored[e.UploadID] = false
		}
	}
	return func(id string) bool { return !seen[id] || !stored[id] }
}

// canonicalReconcileLocation is loc in cost.UploadLocation's form, "" for
// one that isn't an s3://bucket/prefix.
func canonicalReconcileLocation(loc string) string {
	bucket, prefix, err := cost.ParseLocation(loc)
	if err != nil {
		return ""
	}
	return cost.UploadLocation(bucket, prefix)
}
