package cmd

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// rootedDelete is what a delete of an upload held rooted
// (manifest.HeldRootedAt, #2132) adds to the delete of any other (#2141). Its
// manifest records the prefix "/p", and objects of it are under
// /p/uploads/<id>/, where a release before v0.44.0 stored an upload to
// s3://b//p: its data, as a v0.44.0–v0.51.1 resume of a state saved for
// s3://b//p left it, or its manifest too, as such a release stored it. delete
// listed only p/uploads/<id>/, so it left them billed and exited 0 (the #2139
// review, L1), and #2139 refused it.
type rootedDelete struct {
	// roots are the upload's rooted roots (manifest.RootedUploadRoots), each
	// listed whole: /p/uploads/<id>/, then, when path.Join changes p, the
	// root such a release stored a direct upload's files in, /x/y/uploads/<id>/
	// for "/x//y" (#2143).
	roots []string
	// own is /p/uploads/<id>/, which the objects the manifest doesn't name go
	// with the upload from, as they go from p/uploads/<id>/ (#1432). The other
	// root is in the uploads/ tree of the prefix path.Join cleaned, which is
	// another dataset's, so only the objects the manifest names are deleted
	// there, as objects at a prior key are (deletablePriors).
	own string
	// manifests are the keys its final manifest may be stored at under own.
	manifests []string
}

// sweepRoots returns the roots the objects the manifest of upload uploadID,
// read under prefix, doesn't name are deleted from: its own uploads/<id>/
// (uploadRoots), then, for an upload held rooted, /p/uploads/<id>/.
func (r *rootedDelete) sweepRoots(prefix, uploadID string) []string {
	roots := uploadRoots(prefix, uploadID)
	if r != nil {
		roots = append(roots, r.own)
	}
	return roots
}

// listed returns the roots existingObjectsIn lists whole for r, nil for a
// nil r.
func (r *rootedDelete) listed() []string {
	if r == nil {
		return nil
	}
	return r.roots
}

// manifestKeys returns the keys of the upload's final manifest under its
// rooted root, nil for a nil r.
func (r *rootedDelete) manifestKeys() []string {
	if r == nil {
		return nil
	}
	return r.manifests
}

// planRootedDelete returns what a delete of upload m, read under prefix in
// bucket, adds when m is held rooted (rootedDelete), and nil when it isn't:
// one that records another prefix, or "/p" with nothing under its rooted
// roots, which was moved to p/uploads/<id>/ and is deleted as before #2132
// (#2139 review of 7f3f385a, M1). It refuses, deleting nothing:
//
//   - when a listing of a rooted root fails, S3's refusal among them: what of
//     the upload is there can't be told, and a delete that went on would
//     remove the manifest and leave it billed, with nothing naming it;
//   - when path.Join cleans p to the bucket root, as it cleans "x/..": such a
//     release stored a direct upload's files under /uploads/<id>/
//     (manifest.RootedCleanedAtBucketRoot), where no reader reads them, so a
//     delete can't name them;
//   - when a final manifest of the upload is stored both under one of its
//     roots at p and under one of its rooted roots (the M1 copy of the #2139
//     review): each records "/p", so the keys of either name the objects
//     under /p/uploads/<id>/, and deleting the one read would delete the
//     other's data. A copy of a v0.43.1 layout to p/uploads/<id>/, which
//     made it readable before v0.53.0, is one.
func planRootedDelete(ctx context.Context, c s3.ListObjectsV2APIClient, m *manifest.Manifest, bucket, prefix string) (*rootedDelete, error) {
	root, err := manifest.HeldRootedAt(ctx, c, bucket, prefix, m)
	if root == "" {
		return nil, nil
	}
	rd := &rootedDelete{roots: manifest.RootedUploadRoots(m), manifests: manifest.RootedManifestObjectKeys(prefix, m.UploadID)}
	rd.own = rd.roots[0]
	if err == nil && manifest.RootedCleanedAtBucketRoot(m.Prefix) && root == rd.own {
		// The root its files are in is listed after the one it was found
		// held at.
		root, err = rootHoldingObjects(ctx, c, bucket, rd.roots[1:])
	}
	switch {
	case err != nil:
		return nil, fmt.Errorf("refusing to delete upload %s: its manifest %s. Nothing was deleted: a delete that went on "+
			"would remove the manifest and leave whatever of the upload is there billed, with nothing naming it. Allow "+
			"s3:ListBucket on the prefix %s (s3://%s/%s), and run delete again",
			m.UploadID, heldRootedClauseAt(bucket, m.Bucket, m.Prefix, m.UploadID, root, err), root, bucket, root)
	case manifest.RootedCleanedAtBucketRoot(m.Prefix) && root != "" && root != rd.own:
		return nil, fmt.Errorf("refusing to delete upload %s: its manifest %s. A delete can't name its files there: "+
			"s3://%s/%s is also where an upload to the bucket root was stored before v0.44.0, and the readers don't read "+
			"them there either. Nothing was deleted. To remove them by hand, key by key, see %s",
			m.UploadID, heldRootedClauseAt(bucket, m.Bucket, m.Prefix, m.UploadID, root, nil), bucket, root,
			pipeline.StrayPrefixRemovalGuide)
	}
	at, err := finalManifestRoot(ctx, c, bucket, uploadRoots(prefix, m.UploadID))
	if err != nil {
		return nil, fmt.Errorf("unable to list the roots of upload %s, so nothing was deleted: %w", m.UploadID, err)
	}
	rootedAt, err := finalManifestRoot(ctx, c, bucket, rd.roots)
	if err != nil {
		return nil, fmt.Errorf("unable to list the roots of upload %s, so nothing was deleted: %w", m.UploadID, err)
	}
	if at != "" && rootedAt != "" {
		return nil, fmt.Errorf("refusing to delete upload %s: a final manifest of it is stored under both s3://%s/%s and "+
			"s3://%s/%s. Each records the prefix %q, so the keys of either name the objects under s3://%s/%s: one is a "+
			"copy of the other, and deleting the one read would delete the other's data too. Nothing was deleted. To keep "+
			"the upload, remove the copy you don't want by hand; to delete it, remove one of the two manifests, and run "+
			"delete again, which then deletes the objects under both",
			m.UploadID, bucket, at, bucket, rootedAt, m.Prefix, bucket, rd.own)
	}
	return rd, nil
}

// rootHoldingObjects returns the first of roots that holds an object, ""
// when none does; with an error, the root whose listing failed.
func rootHoldingObjects(ctx context.Context, c s3.ListObjectsV2APIClient, bucket string, roots []string) (string, error) {
	for _, root := range roots {
		out, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root),
			MaxKeys: aws.Int32(1)})
		if err != nil {
			return root, fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
		}
		if len(out.Contents) > 0 {
			return root, nil
		}
	}
	return "", nil
}

// finalManifestRoot returns the first of roots, upload roots each ending in
// "/", that holds a final manifest object directly in it, "" when none does.
// A listing that fails is an error.
func finalManifestRoot(ctx context.Context, c s3.ListObjectsV2APIClient, bucket string, roots []string) (string, error) {
	for _, root := range roots {
		pages := s3.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
			Prefix: aws.String(root + "manifest")})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return "", fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
			}
			for _, o := range page.Contents {
				if name := strings.TrimPrefix(aws.ToString(o.Key), root); isFinalManifestName(name) {
					return root, nil
				}
			}
		}
	}
	return "", nil
}

// needsRootedListing reports whether a delete's guard (checkDeleteGuard)
// lists RootedUploadsPrefix(prefix) too, for the versions a release before
// v0.44.0 stored for s3://b//p that may build on the upload it deletes
// (#2141): when the upload, target, or a version the listing under p found,
// in all, records the prefix "/p", or may have been written by such a
// release (manifest.MayPredateV044). Such a version is built on one such a
// release wrote, so a dataset every version of which a release since
// v0.51.0 wrote lists nothing under /p/, and a role whose policy covers only
// p/* deletes it as before. target is nil for an upload with no final
// manifest, which no version builds on.
func needsRootedListing(prefix string, target *manifest.Manifest, all []*manifest.Manifest) bool {
	if manifest.RootedUploadsPrefix(prefix) == "" {
		return false
	}
	for _, m := range append([]*manifest.Manifest{target}, all...) {
		if m != nil && (manifest.IsRootedPrefix(m.Prefix) || manifest.MayPredateV044(m)) {
			return true
		}
	}
	return false
}

// rootedListingError is the guard's refusal when the listing of base, the
// RootedUploadsPrefix of the prefix, fails (#2141): whether a version stored
// there builds on upload uploadID can't be told, and no flag overrides that,
// as none overrides a failed listing under the prefix (#1026).
func rootedListingError(bucket, base, uploadID string, err error) error {
	return fmt.Errorf("refusing to delete upload %s: a version stored under s3://%s/%s, where a release before v0.44.0 "+
		"stored an upload to s3://%s/%s, may build on it, and the listing there failed (%w). Nothing was deleted. Allow "+
		"s3:ListBucket on the prefix %s, and run delete again",
		uploadID, bucket, base, bucket, strings.TrimSuffix(base, "/uploads/"), err, base)
}

// listRootedUploadIDs is listUploadIDs under RootedUploadsPrefix(prefix): the
// IDs of the uploads stored there that have a final manifest, and of those
// that have only a partial one.
func listRootedUploadIDs(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix string) (final, interrupted []string,
	err error) {
	base := manifest.RootedUploadsPrefix(prefix)
	seen, partial := map[string]bool{}, map[string]bool{}
	var partialOrder []string
	pages := s3.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(base)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, o := range page.Contents {
			id, name, ok := manifest.UploadIDFromKey(base, aws.ToString(o.Key))
			switch {
			case !ok:
			case isFinalManifestName(name) && !seen[id]:
				seen[id] = true
				final = append(final, id)
			case isPartialManifestName(name) && !partial[id]:
				partial[id] = true
				partialOrder = append(partialOrder, id)
			}
		}
	}
	for _, id := range partialOrder {
		if !seen[id] {
			interrupted = append(interrupted, id)
		}
	}
	return final, interrupted, nil
}

// readRootedManifests reads the manifests of the uploads stored under
// RootedUploadsPrefix(prefix) (listRootedUploadIDs), but uploadID's, the
// upload deleted, and those of known, the IDs the listing under prefix found:
// the final manifest of each, read there (manifest.DownloadOptions.
// RootedLocation), and the partial manifest of each that has none (#1625). One
// that can't be read is unreadable, as one under prefix is (#919), and so is
// a partial one that records another upload ID (readPartialManifests). A
// listing that fails is rootedListingError.
func readRootedManifests(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, uploadID string,
	known []string) (finals, partials []*manifest.Manifest, unreadable []unreadableManifest, err error) {
	final, interrupted, err := listRootedUploadIDs(ctx, s3Client, bucket, prefix)
	if err != nil {
		return nil, nil, nil, rootedListingError(bucket, manifest.RootedUploadsPrefix(prefix), uploadID, err)
	}
	skip := map[string]bool{uploadID: true}
	for _, id := range known {
		skip[id] = true
	}
	for _, id := range final {
		if skip[id] {
			continue
		}
		m, _, err := manifest.DownloadFromS3WithOptions(ctx, s3Client, kmsClient, bucket, prefix, id,
			manifest.DownloadOptions{RootedLocation: true})
		switch {
		case manifest.IsNotFound(err):
		case err != nil:
			unreadable = append(unreadable, unreadableManifest{UploadID: id, Err: err})
		default:
			finals = append(finals, m)
		}
	}
	for _, id := range interrupted {
		if skip[id] {
			continue
		}
		m, err := manifest.DownloadRootedPartialManifest(ctx, s3Client, kmsClient, bucket, prefix, id)
		switch {
		case manifest.IsNotFound(err):
		case err != nil:
			unreadable = append(unreadable, unreadableManifest{UploadID: id, Err: err})
		case m.UploadID != id:
			unreadable = append(unreadable, unreadableManifest{UploadID: id,
				Err: &manifest.UploadIDMismatchError{Requested: id, Recorded: m.UploadID}})
		default:
			partials = append(partials, m)
		}
	}
	return finals, partials, unreadable, nil
}

// isOwnObject reports whether key is under one of upload m's own roots, read
// from readPrefix: its uploads/<id>/ and that root's pre-#1012 twin
// (uploadRoots), and, when m records the prefix "/p", /p/uploads/<id>/.
func isOwnObject(readPrefix string, m *manifest.Manifest, key string) bool {
	roots := uploadRoots(readPrefix, m.UploadID)
	if rooted := manifest.RootedUploadRoots(m); len(rooted) > 0 {
		roots = append(roots, rooted[0])
	}
	for _, r := range roots {
		if strings.HasPrefix(key, r) {
			return true
		}
	}
	return false
}

// guardTarget is the manifest of the upload a delete removes that its guard
// judges (needsRootedListing): m for one with a final manifest, nil for an
// interrupted one, or one with no manifest, which no version builds on.
func guardTarget(m *manifest.Manifest, interrupted *uploadManifestState, orphan *orphanState) *manifest.Manifest {
	if interrupted != nil || orphan != nil {
		return nil
	}
	return m
}

// rootedOrphanError refuses the delete of upload uploadID, which has no
// manifest under prefix, when objects are under its rooted roots too,
// rooted's (#2141): a run of a release before v0.44.0 for s3://b//p stored
// them, and nothing says whether it is still storing them, as an orphan's
// listing says of its roots under prefix (#1563). The guide says how to
// remove them by hand.
func rootedOrphanError(bucket, prefix, uploadID string, rooted *rootedDelete) error {
	return fmt.Errorf("refusing to delete upload %s: it has no manifest under s3://%s/%s, and objects are under "+
		"s3://%s/%s too, where a release before v0.44.0 stored an upload to s3://%s//%s. Nothing was deleted. To "+
		"remove them by hand, key by key, see %s", uploadID, bucket, manifest.UploadsPrefix(prefix)+uploadID+"/", bucket,
		rooted.own, bucket, manifest.NormalizePrefix(prefix), pipeline.StrayPrefixRemovalGuide)
}
