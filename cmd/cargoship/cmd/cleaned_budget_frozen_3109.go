package cmd

// FROZEN FOR #3109. #3168 removed the direct files a release before
// v0.52.0 stored under a prefix as path.Join cleaned it: no command but
// `budget reconcile` reads or acts on them. The budget code, under the
// patch freeze until its redesign (#3109), still calls holdCleanedRoots, so
// it is kept here as it was, moved whole from reconcile_cleaned_root.go,
// and nothing else may call it (TestCleanedHelpersAreBudgetsAlone). Remove
// this file with the budget code's call in #3109.
//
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
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// holdCleanedRoots judges, of open, the uploads of the entries recorded open
// at prefix in bucket, each whose final manifest uploads, the listing there
// (listReconcileLocationCounting), doesn't hold, when prefix is one path.Join
// changes. It lists the upload's root under the prefix cleaned, as
// addCleanedFiles does an upload's it reads the manifest of (#2137)
// (whyHeldAtCleanedRoot). When that root holds objects but no final manifest
// of the upload, or S3 denies listing it, the upload is held unmeasured,
// with a reason naming the root, and none of it counted
// (ListedUpload.Unmeasured): with no manifest, which of them are its own
// can't be told, and a count without them would book them as deleted, so
// its entries stay open as they are (ReconcileManifestOnly). An empty root
// leaves the upload as the listing has it, gone when it has none, so an
// entry held is closed by the first reconcile after the objects there are
// deleted. A root that holds a final manifest of the upload, plain or
// encrypted, is the upload stored at the prefix cleaned. When listed, the
// locations this run lists, holds that prefix's, the upload is left as the
// listing has it too, so that a listing there finds it as a copy (a replica,
// or a move with --adopt), as before #2136. #2153 review, M1: held, it was
// found at prefix, so the listing of the prefix cleaned judged it untracked
// there, a move to it couldn't be booked, and --adopt opened a second entry
// of it. When listed doesn't, it is held, naming the --location that judges
// it (#2153 delta review, L-a): left, it was gone, while S3 bills it there.
// missing is S3 answering that the bucket doesn't exist; any other failure
// is an error.
func holdCleanedRoots(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix string, open []string, listed map[string]bool,
	uploads map[string]cost.ListedUpload) (missing bool, err error) {
	cleaned := manifest.CleanedPrefix(prefix)
	if cleaned == "" {
		return false, nil
	}
	location, cleanedAt := cost.UploadLocation(bucket, prefix), cost.UploadLocation(bucket, cleaned)
	for _, id := range open {
		if uploads[id].Manifest || !manifest.IsUploadIDSegment(id) {
			continue
		}
		why, missing, err := whyHeldAtCleanedRoot(ctx, c, bucket, manifest.UploadKey(cleaned, id, ""), cleanedAt, listed[cleanedAt])
		switch {
		case err != nil:
			return false, err
		case missing:
			return true, nil
		case why == "":
			continue
		}
		u := uploads[id]
		u.Data, u.Rebalance, u.Small, u.Within = nil, nil, nil, nil // #2275: Small counts Data's classes
		u.Unmeasured = fmt.Sprintf("no manifest of it is stored under %q to name its files, and %s: reconcile counts none of its data, "+
			"since a count without them would book them as deleted", location, why)
		uploads[id] = u
	}
	return false, nil
}

// whyHeldAtCleanedRoot is why an upload whose root under the prefix cleaned
// (cleanedAt, which this run lists when listed) is root in bucket is held
// (holdCleanedRoots), or "" when it isn't: root is empty, or holds a final
// manifest of it and listed. It lists root's first page with an object, and
// when that page holds no final manifest and more follow, the root's
// manifest. keys, one page: each final manifest's name begins so, and sorts
// after the files/ an upload's root holds.
func whyHeldAtCleanedRoot(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, root, cleanedAt string, listed bool) (why string,
	missing bool, err error) {
	where := "s3://" + bucket + "/" + root
	denied := func(err error) string {
		return fmt.Sprintf("S3 denied listing its root under the prefix cleaned, %q (%v)", where, err)
	}
	pages := newObjectPages(c, bucket, root)
	first, err := pages.firstObjects(ctx)
	switch {
	case isAccessDenied(err):
		return denied(err), false, nil
	case err != nil:
		return "", false, err
	case pages.missing:
		return "", true, nil
	case len(first) == 0:
		return "", false, nil // none of it there: the listing has all of it
	}
	own := finalManifestAmong(root, first)
	if !own && pages.pages.HasMorePages() {
		out, err := s3list.ListObjectsV2(ctx, c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root + "manifest.")})
		switch {
		case isAccessDenied(err):
			return denied(fmt.Errorf("list %q: %w", where+"manifest.", err)), false, nil
		case isNoSuchBucket(err):
			return "", true, nil
		case err != nil:
			return "", false, fmt.Errorf("list %q: %w", where+"manifest.", err)
		}
		own = finalManifestAmong(root, out.Contents)
	}
	switch {
	case own && listed:
		return "", false, nil // the upload stored at the prefix cleaned: its listing there judges it
	case own:
		return fmt.Sprintf("its root under the prefix cleaned, %q, holds a final manifest of it, the upload stored at %q, which this run "+
			"doesn't list (a run with --location %s judges it there, as a copy or a move)", where, cleanedAt, shellArg(cleanedAt)), false, nil
	}
	return fmt.Sprintf("its root under the prefix cleaned, %q, holds objects but no final manifest, which may be files of it a direct "+
		"upload before v0.52.0 stored there, or another upload's stored at %q", where, cleanedAt), false, nil
}

// finalManifestAmong reports whether objects hold a final manifest directly
// in root, plain or encrypted (isFinalManifestName).
func finalManifestAmong(root string, objects []s3types.Object) bool {
	for _, o := range objects {
		if name, ok := strings.CutPrefix(aws.ToString(o.Key), root); ok && isFinalManifestName(name) {
			return true
		}
	}
	return false
}

// Moved whole from scuttle_cleaned.go (#3168): the budget record of a
// sweep (listBeforeSweep) still takes it; a scuttle passes none.

// sweptCleaned is what a sweep's budget record counts of what is kept under
// the prefix cleaned (listBeforeSweep): cleaned is, by upload, every object
// of the upload's root there (bindKeptCleaned).
type sweptCleaned struct {
	cleaned map[uploadAt]cleanedFiles
}

// Moved whole from delete.go (#3168): budget reconcile still calls it
// (budget_reconcile.go), and nothing else does.

// uploadCleanedCopies maps the manifest.CleanedCopyKey of each of m's direct
// files, read from readPrefix, to whether that key is in an upload root below
// the upload's own there (#2126): where a direct upload before #2052 stored
// the file, and a resume with #2052 kept that run's copy of it, which a store
// can hold as one object with the file (#2125). A key that is one of m's
// objects' own is no copy. A delete removes every file of the upload, so it
// deletes their copies too, as objects at a prior key: only when no upload's
// manifest is stored in a root the copy is in (uploadPriorKeys, #2088 review
// H1), and never a nested one (uploadOwnObjectKeys, #2125 review B1′).
func uploadCleanedCopies(m *manifest.Manifest, readPrefix string) map[string]bool {
	if len(m.Chunks) > 0 {
		return nil
	}
	groups := uploadObjectKeyGroups(m, readPrefix)
	own := map[string]bool{}
	for _, g := range groups {
		for _, k := range g {
			own[k] = true
		}
	}
	copies := map[string]bool{}
	for _, g := range groups {
		if c, nested, ok := manifest.CleanedCopyKey(readPrefix, g[0]); ok && !own[c] {
			copies[c] = nested
		}
	}
	return copies
}
