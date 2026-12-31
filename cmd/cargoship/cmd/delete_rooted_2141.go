package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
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

// cleanedRoots returns the roots of r but its own, nil for a nil r: the root
// a release before v0.44.0 stored a direct upload's files in when path.Join
// changed its prefix (#2143), in the uploads/ tree of the prefix it cleaned
// to, where only the objects the manifest names are deleted.
func (r *rootedDelete) cleanedRoots() []string {
	if r == nil || len(r.roots) < 2 {
		return nil
	}
	return r.roots[1:]
}

// unlistedWhere says where unlisted, the objects of upload uploadID under its
// roots that its manifest, read under prefix in bucket, doesn't name, are:
// under its own uploads/<id>/, and, for an upload held rooted, under
// /p/uploads/<id>/, named in full, as that is no root under the prefix
// (#2472 review, N5).
func (r *rootedDelete) unlistedWhere(bucket, prefix, uploadID string, unlisted []string) string {
	own := "uploads/" + uploadID + "/"
	if r == nil {
		return own
	}
	var under, rooted bool
	for _, k := range unlisted {
		if strings.HasPrefix(k, r.own) {
			rooted = true
		} else {
			under = true
		}
	}
	switch {
	case under && rooted:
		return fmt.Sprintf("%s and s3://%s/%s", own, bucket, r.own)
	case rooted:
		return "s3://" + bucket + "/" + r.own
	}
	return own
}

// printKeptUnderCleanedRoot names on w kept, the objects under a cleaned root of an
// upload held rooted (cleanedRoots) that its manifest doesn't name. delete
// keeps them, as that root is also where an upload to the prefix path.Join
// cleaned to was stored, but it kept them without a word (the #2472 review,
// N2).
func printKeptUnderCleanedRoot(w io.Writer, bucket string, kept []string, uploadID string) {
	if len(kept) == 0 {
		return
	}
	root := kept[0][:strings.Index(kept[0], "/uploads/"+uploadID+"/")]
	_, _ = fmt.Fprintf(w, "⚠️ Not deleted:      %d object(s) under s3://%s/%s/uploads/%s/ the manifest doesn't name. A release "+
		"before v0.44.0 stored this upload's files there, and the uploads to s3://%s/%s too, so they may be another's; "+
		"if they are this one's, remove them by hand (%s):\n", len(kept), bucket, root, uploadID, bucket, root,
		pipeline.StrayPrefixRemovalGuide)
	for i, k := range kept {
		if i == 10 {
			_, _ = fmt.Fprintf(w, "     ... and %d more\n", len(kept)-10)
			break
		}
		_, _ = fmt.Fprintf(w, "     - s3://%s/%s\n", bucket, termsafe.LineFor(w, k)) // #2879
	}
}

// notStoredError is delete's error for upload uploadID when nothing of it is
// stored under prefix in bucket (#2331): notFound is the manifest read's.
// It looks under the upload's rooted roots (rootedOrphanRoots) first, where
// a run of a release before v0.44.0 for s3://b//p stored it, as it said
// "nothing else is stored" of an upload stored only there (the #2472 review,
// I1): an object there is rootedOrphanError, and a listing that fails is
// named. Then under its root under the prefix as path.Join cleaned it, where
// a direct run before v0.52.0 stored its files (cleanedNotStoredError, the
// #2572 review, (b)). It lists those roots, notStoredRoots, and no others.
func notStoredError(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, uploadID string,
	open []*rootedListing, notFound error) error {
	rooted, cleaned := notStoredRoots(prefix, uploadID)
	root, failed := rootHoldingObjects(ctx, c, bucket, rooted)
	switch {
	case root != "":
		return rootedOrphanError(ctx, c, bucket, prefix, uploadID, root, notFound)
	case len(failed) > 0:
		at, errs := failedRootsAt(bucket, prefix, failed)
		return fmt.Errorf("no manifest is stored for upload %s under s3://%s/%s, and nothing else is stored under its "+
			"uploads/%s/; whether anything is stored under %s, can't be told (%s); check the upload ID and the prefix "+
			"(%w)", uploadID, bucket, prefix, uploadID, at, errs, notFound)
	}
	if err := cleanedNotStoredError(ctx, c, bucket, prefix, uploadID, cleaned, notFound); err != nil {
		return err
	}
	if len(open) > 0 { // #2484
		at, errs := failedRootsAt(bucket, prefix, open)
		return fmt.Errorf("no manifest is stored for upload %s under s3://%s/%s, and nothing else is stored under its "+
			"uploads/%s/; whether a multipart upload of it is open under %s, can't be told (%s); check the upload ID and "+
			"the prefix (%w)", uploadID, bucket, prefix, uploadID, at, errs, notFound)
	}
	return fmt.Errorf("no manifest is stored for upload %s under s3://%s/%s, and nothing else is stored under its uploads/%s/; "+
		"check the upload ID and the prefix (%w)", uploadID, bucket, prefix, uploadID, notFound)
}

// notStoredRoots returns the roots outside upload uploadID's own
// uploads/<id>/ under prefix whose objects notStoredError lists, in its
// order: rooted, its rooted roots (rootedOrphanRoots), then cleaned, its
// root under the prefix as path.Join cleaned it (cleanedUploadRoot), "" when
// there is none. The check after a delete's or a prune's deletes names the
// permission each of those listings takes (removal.unlisted) from them, so
// a role granted what it names gets past each (#3147 review round 8).
func notStoredRoots(prefix, uploadID string) (rooted []string, cleaned string) {
	return rootedOrphanRoots(prefix, uploadID), cleanedUploadRoot(prefix, uploadID)
}

// cleanedNotStoredError is notStoredError for upload uploadID when objects
// are stored under root, its root under prefix as path.Join cleaned it
// (cleanedUploadRoot), or whether any are can't be told; nil otherwise (the
// #2572 review, (b)). A direct run of a release before v0.52.0 to a prefix
// with a // or a . or .. segment stores nothing under its uploads/<id>/
// until it first saves its partial manifest, and its files there, so one
// that stopped before that left only them; and so did a delete of such an
// upload by an earlier release (#2568). The error said "nothing else is
// stored" of the upload, and to check the upload ID and the prefix, which
// were right. No manifest binds the objects to the upload, so delete names
// them and deletes nothing.
func cleanedNotStoredError(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, uploadID, root string,
	notFound error) error {
	if root == "" {
		return nil
	}
	at, failed := rootHoldingObjects(ctx, c, bucket, []string{root})
	switch {
	case len(failed) > 0:
		return fmt.Errorf("no manifest is stored for upload %s under s3://%s/%s, and nothing else is stored under its "+
			"uploads/%s/; whether anything is stored under s3://%s/%s, where a direct upload of a release from v0.31.0 to "+
			"v0.51.1 to s3://%s/%s stored its files, can't be told (%v); check the upload ID and the prefix (%w)", uploadID,
			bucket, prefix, uploadID, bucket, root, bucket, prefix, failed[0].err, notFound)
	case at != "":
		return fmt.Errorf("no manifest is stored for upload %s under s3://%s/%s, and nothing else is stored under its "+
			"uploads/%s/, but objects are stored under s3://%s/%s, where a direct upload of a release from v0.31.0 to "+
			"v0.51.1 to s3://%s/%s stored its files: a run of one that stopped before it first saved its partial manifest "+
			"leaves them there, and so did a delete of such an upload by an earlier release. With no manifest to say they "+
			"are this upload's, delete doesn't delete them; if they are, remove them by hand (%s) (%w)", uploadID, bucket,
			prefix, uploadID, bucket, root, bucket, prefix, pipeline.StrayPrefixRemovalGuide, notFound)
	}
	return nil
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
//     made it readable before v0.53.0, is one. An object at a manifest's key
//     that m names as one of its files is that file (ownFileKeys).
//
// #2514: every root it plans is upload uploadID's, the one deleted. A
// manifest that records "/p" and another upload ID, read under p, names that
// upload's rooted roots, and is refused (namesOthersRootedRoots): a partial
// one, which --allow-relocated doesn't re-key, is refused before
// (loadInterruptedUpload).
func planRootedDelete(ctx context.Context, c s3.ListObjectsV2APIClient, m *manifest.Manifest, bucket, prefix,
	uploadID string) (*rootedDelete, error) {
	if namesOthersRootedRoots(m.UploadID, m.Prefix, prefix, uploadID) {
		return nil, fmt.Errorf("refusing to delete upload %s: its manifest records upload ID %q and the prefix %q, so "+
			"its rooted roots are that upload's, not this one's. Nothing was deleted", uploadID, m.UploadID, m.Prefix)
	}
	root, err := manifest.HeldRootedAt(ctx, c, bucket, prefix, m)
	if root == "" {
		return nil, nil
	}
	// #2472 review, I2: a release before v0.44.0 stored a direct upload's
	// files at /p/uploads/<id>/<path>, so a source file named manifest.json
	// at the top of the tree is at a key a final manifest has. It is the
	// upload's file, named as such, not a manifest.
	files := ownFileKeys(m, prefix)
	rd := &rootedDelete{roots: manifest.RootedUploadRoots(m)}
	rd.own = rd.roots[0]
	// #2545: under its own root only, "/p//uploads/<id>/" for one that
	// records "/p/": "/p/uploads/<id>/" is then the cleaned root, another
	// dataset's tree, where a manifest at the upload's ID is a copy's.
	for _, k := range manifest.RootedManifestObjectKeys(prefix, uploadID) {
		if strings.HasPrefix(k, rd.own) && !files[k] {
			rd.manifests = append(rd.manifests, k)
		}
	}
	if err == nil && manifest.RootedCleanedAtBucketRoot(m.Prefix) && root == rd.own {
		// The root its files are in is listed after the one it was found
		// held at.
		var failed []*rootedListing
		if root, failed = rootHoldingObjects(ctx, c, bucket, rd.roots[1:]); len(failed) > 0 {
			root, err = failed[0].root, failed[0].err
		}
	}
	// #2779: the upload ID and the root are a manifest's and a listing's, so
	// each refusal is written so it can't act on the terminal.
	switch {
	case err != nil:
		return nil, errors.New(terminalSafe(fmt.Sprintf("refusing to delete upload %s: its manifest %s. Nothing was "+
			"deleted: a delete that went on would remove the manifest and leave whatever of the upload is there billed, "+
			"with nothing naming it. Allow s3:ListBucket on the prefix %s (s3://%s/%s), and run delete again",
			m.UploadID, heldRootedClause(bucket, m.Bucket, m.Prefix, m.UploadID, root, err), root, bucket, root)))
	case manifest.RootedCleanedAtBucketRoot(m.Prefix) && root != "" && root != rd.own:
		return nil, errors.New(terminalSafe(fmt.Sprintf("refusing to delete upload %s: its manifest %s. A delete can't "+
			"name its files there: s3://%s/%s is also where an upload to the bucket root was stored before v0.44.0, and "+
			"the readers don't read them there either. Nothing was deleted. To remove them by hand, key by key, see %s",
			m.UploadID, heldRootedClause(bucket, m.Bucket, m.Prefix, m.UploadID, root, nil), bucket, root,
			pipeline.StrayPrefixRemovalGuide)))
	}
	at, err := finalManifestRoot(ctx, c, bucket, uploadRoots(prefix, uploadID), files)
	if err != nil {
		return nil, fmt.Errorf("unable to list the roots of upload %s, so nothing was deleted: %w", m.UploadID, err)
	}
	rootedAt, err := finalManifestRoot(ctx, c, bucket, rd.roots, files)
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
// when none does, and failed, each root whose listing failed. #2545: it
// lists every root, so an object under one is found past another whose
// listing failed, and each that failed is named: an upload has two rooted
// roots of its own (rootedOwnRoots).
func rootHoldingObjects(ctx context.Context, c s3.ListObjectsV2APIClient, bucket string, roots []string) (string,
	[]*rootedListing) {
	var failed []*rootedListing
	for _, root := range roots {
		out, err := s3list.ListObjectsV2(ctx, c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root),
			MaxKeys: aws.Int32(1)})
		if err != nil {
			failed = append(failed, &rootedListing{root: root, err: fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)})
			continue
		}
		if len(out.Contents) > 0 {
			return root, nil
		}
	}
	return "", failed
}

// ownFileKeys is the set of keys upload m, read under prefix, names its files
// at: the key each is read from, the other spelling of it, held rooted, and
// the keys an earlier release stored it at (manifest.ObjectKeys). It is how
// dropDataFilesAtManifestKeys tells a file from a manifest (#1021).
func ownFileKeys(m *manifest.Manifest, prefix string) map[string]bool {
	at := manifest.NewObjectKeys(m, prefix)
	keys := make(map[string]bool)
	for _, f := range m.Files {
		if f.S3Key == "" {
			continue
		}
		k := at.Key(f.S3Key)
		keys[f.S3Key], keys[k] = true, true
		if twin, ok := at.RootedTwin(k); ok {
			keys[twin] = true
		}
		for _, alt := range at.Alternates(k) {
			keys[alt] = true
		}
	}
	return keys
}

// finalManifestRoot returns the first of roots, upload roots each ending in
// "/", that holds a final manifest object directly in it, "" when none does:
// an object at one of files, which the upload names as one of its files
// (ownFileKeys), is not one (#2472 review, I2). A listing that fails is an
// error.
func finalManifestRoot(ctx context.Context, c s3.ListObjectsV2APIClient, bucket string, roots []string,
	files map[string]bool) (string, error) {
	for _, root := range roots {
		pages := s3list.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
			Prefix: aws.String(root + "manifest")})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return "", fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
			}
			for _, o := range page.Contents {
				key := aws.ToString(o.Key)
				if name := strings.TrimPrefix(key, root); isFinalManifestName(name) && !files[key] {
					return root, nil
				}
			}
		}
	}
	return "", nil
}

// rootedListingTrigger returns why a delete's guard (checkDeleteGuard) lists
// RootedUploadsPrefix(prefix) too, for the versions a release before v0.44.0
// stored for s3://b//p that may build on upload uploadID, which it deletes
// (#2141), and "" when it doesn't. It does when target, the upload's final
// manifest, or a version the listing under p found, in all, records the
// prefix "/p"; or when target, or a version in all that depends on it
// (manifest.DependentUploads, transitively) or names its objects (keys,
// manifest.ReferencingUploads), may have been written by such a release
// (manifest.MayPredateV044). target is nil for an upload with no final
// manifest, which no version builds on.
//
// A version such a release stored under /p/uploads/ that builds on the
// upload, directly or through others, has one such a release, or a release
// before v0.51.0, wrote between them and the upload, or is built on the
// upload itself, which one wrote. So the format is judged only on the upload
// and those that depend on it (the #2472 review): a dataset whose newest
// version a release since v0.51.0 wrote is deleted from the newest down, by
// a role whose policy covers only p/*, as before, whatever its older
// versions' formats. The residual is a version a release before v0.44.0
// stored under /p/uploads/ on one a release since v0.51.0 wrote: a binary of
// such a release run on the dataset after v0.51.0. Its delete lists nothing
// under /p/, and strands it.
func rootedListingTrigger(prefix, uploadID string, target *manifest.Manifest, keys []string, all []*manifest.Manifest) string {
	if manifest.RootedUploadsPrefix(prefix) == "" {
		return ""
	}
	for _, m := range append([]*manifest.Manifest{target}, all...) {
		if m != nil && manifest.IsRootedPrefix(m.Prefix) {
			return fmt.Sprintf("upload %s records the prefix %q", recordedOrRead(m, target, uploadID), m.Prefix)
		}
	}
	if manifest.MayPredateV044(target) {
		return formatClause(uploadID, target)
	}
	deps := unionIDs(manifest.DependentUploads(uploadID, all), manifest.ReferencingUploads(keys, all, prefix, uploadID))
	for _, m := range all {
		if m.UploadID != uploadID && slices.Contains(deps, m.UploadID) && manifest.MayPredateV044(m) {
			return formatClause(m.UploadID, m)
		}
	}
	return ""
}

// recordedOrRead is the upload ID a reason names for m: uploadID, the ID the
// upload deleted is stored as, for target, which may record another (#1426).
func recordedOrRead(m, target *manifest.Manifest, uploadID string) string {
	if m == target {
		return uploadID
	}
	return m.UploadID
}

// formatClause says why upload id, of manifest m, may have been written by
// a release before v0.44.0 (manifest.MayPredateV044).
func formatClause(id string, m *manifest.Manifest) string {
	if m.Version == "" {
		return fmt.Sprintf("upload %s records no manifest format, as a release before v0.51.0 may have written it", id)
	}
	return fmt.Sprintf("upload %s records manifest format %s, which every release before v0.51.0 wrote", id, m.Version)
}

// olderVersionClause returns why one of all, the versions under a prefix,
// may have been written by a release before v0.44.0, or records the prefix
// "/p" such a release saved, and "" when none does.
func olderVersionClause(all []*manifest.Manifest) string {
	for _, m := range all {
		if manifest.IsRootedPrefix(m.Prefix) {
			return fmt.Sprintf("upload %s records the prefix %q", m.UploadID, m.Prefix)
		}
	}
	for _, m := range all {
		if manifest.MayPredateV044(m) {
			return formatClause(m.UploadID, m)
		}
	}
	return ""
}

// rootedListingError is the guard's refusal when the listing of base, one of
// the RootedUploadsPrefixes of the prefix, fails (#2141, #2545): whether a
// version stored there builds on upload uploadID can't be told, and no flag
// overrides that, as none overrides a failed listing under the prefix
// (#1026). why is the rootedListingTrigger that made the guard list there
// (#2472 review, N5).
func rootedListingError(bucket, base, uploadID, why string, err error) error {
	return fmt.Errorf("refusing to delete upload %s: a version stored under s3://%s/%s, where %s, may build on it, as "+
		"%s, and the listing there failed (%w). Nothing was deleted. Allow s3:ListBucket on the prefix %s, and run "+
		"delete again", uploadID, bucket, base, manifest.RootedStoredBy(bucket, base), why, err, base)
}

// listRootedUploadIDs is listUploadIDs under base, one of the
// RootedUploadsPrefixes of the prefix: the IDs of the uploads stored there
// that have a final manifest, and of those that have only a partial one.
func listRootedUploadIDs(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, base string) (final, interrupted []string,
	err error) {
	seen, partial := map[string]bool{}, map[string]bool{}
	var partialOrder []string
	pages := s3list.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(base)})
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

// readRootedManifests reads the manifests of the uploads stored under each
// of the RootedUploadsPrefixes of prefix (listRootedUploadIDs), "/p/uploads/"
// and "/p//uploads/" (#2545), but uploadID's, the upload deleted, and those
// of known, the IDs the listing under prefix found: the final manifest of
// each, read there (manifest.DownloadOptions.RootedLocation), and the partial
// manifest of each that has none there (#1625). One that can't be read is
// unreadable, as one under prefix is (#919), and so is a partial one that
// records another upload ID (readPartialManifests), and one whose read S3
// refused (#2543). A listing that fails is rootedListingError, naming why,
// the rootedListingTrigger.
func readRootedManifests(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, uploadID, why string,
	known []string) (finals, partials []*manifest.Manifest, unreadable []unreadableManifest, err error) {
	skip := map[string]bool{uploadID: true}
	for _, id := range known {
		skip[id] = true
	}
	for _, base := range manifest.RootedUploadsPrefixes(prefix) {
		final, interrupted, err := listRootedUploadIDs(ctx, s3Client, bucket, base)
		if err != nil {
			return nil, nil, nil, rootedListingError(bucket, base, uploadID, why, err)
		}
		f, p, u := readRootedManifestsUnder(ctx, s3Client, kmsClient, bucket, prefix, base, final, interrupted, skip)
		finals, partials, unreadable = append(finals, f...), append(partials, p...), append(unreadable, u...)
	}
	return finals, partials, unreadable, nil
}

// readRootedManifestsUnder is readRootedManifests for the uploads listed
// under base: final, those with a final manifest there, and interrupted,
// those with only a partial one. It adds each final one's ID to skip, so an
// upload with a final manifest under both bases is read once.
func readRootedManifestsUnder(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, base string,
	final, interrupted []string, skip map[string]bool) (finals, partials []*manifest.Manifest, unreadable []unreadableManifest) {
	for _, id := range final {
		if skip[id] {
			continue
		}
		skip[id] = true
		m, _, err := manifest.DownloadFromS3WithOptions(ctx, s3Client, kmsClient, bucket, prefix, id,
			manifest.DownloadOptions{RootedLocation: true})
		switch {
		// #2543: S3's refusal of the read there is the not-found it wraps
		// (manifest.RootedReadRefusedError), as a read by URL reports it.
		// Here it is a version listed there that may build on the upload:
		// taken for one that isn't there, it was stranded by a delete that
		// went on. It is unreadable, which refuses the delete (#919).
		case errors.As(err, new(*manifest.RootedReadRefusedError)):
			unreadable = append(unreadable, unreadableManifest{UploadID: id, Err: err})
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
		m, err := manifest.DownloadRootedPartialManifestUnder(ctx, s3Client, kmsClient, bucket, prefix, base, id)
		switch {
		case manifest.IsNotFound(err):
		case err != nil:
			unreadable = append(unreadable, unreadableManifest{UploadID: id, Err: err})
		case m.UploadID != id:
			unreadable = append(unreadable, unreadableManifest{UploadID: id,
				Err: &manifest.UploadIDMismatchError{Requested: id, Recorded: m.UploadID}, Prefix: m.Prefix})
		default:
			partials = append(partials, m)
		}
	}
	return finals, partials, unreadable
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
// judges (rootedListingTrigger): m for one with a final manifest, nil for an
// interrupted one, or one with no manifest, which no version builds on.
func guardTarget(m *manifest.Manifest, interrupted *uploadManifestState, orphan *orphanState) *manifest.Manifest {
	if interrupted != nil || orphan != nil {
		return nil
	}
	return m
}

// rootedOrphanRoots returns the roots a release before v0.44.0 stored the
// objects of upload uploadID in for s3://b//p, p being prefix however it was
// spelled: /p/uploads/<id>/, then, when path.Join changes p, the root such a
// release stored a direct upload's files in (manifest.RootedUploadRoots),
// then /p//uploads/<id>/, where its sync stored one to s3://b//p/ (#2545). It
// is nil at a bucket root.
func rootedOrphanRoots(prefix, uploadID string) []string {
	p := manifest.NormalizePrefix(prefix)
	if p == "" {
		return nil
	}
	roots := manifest.RootedUploadRoots(&manifest.Manifest{UploadID: uploadID, Prefix: "/" + p})
	if own := rootedOwnRoots(prefix, uploadID); !slices.Contains(roots, own[1]) {
		roots = append(roots, own[1])
	}
	return roots
}

// rootedOwnRoots returns the roots of upload uploadID's own objects under
// each of manifest.RootedUploadsPrefixes(prefix): /p/uploads/<id>/, where a
// release before v0.44.0 stored an upload to s3://b//p, then
// /p//uploads/<id>/, where its sync stored one to s3://b//p/ (#2545). Unlike
// a root path.Join cleaned to (manifest.RootedCleanedRoot), each is in no
// other dataset's uploads/ tree. It is nil at a bucket root.
func rootedOwnRoots(prefix, uploadID string) []string {
	var roots []string
	for _, base := range manifest.RootedUploadsPrefixes(prefix) {
		roots = append(roots, base+uploadID+"/")
	}
	return roots
}

// rootedStoredAt says which releases stored what is under root, a rooted
// root of an upload read under prefix in bucket (rootedOrphanRoots): "a
// release before v0.52.0 stored an upload to s3://b//p/" for one under
// /p//uploads/ (#2545), and "… to s3://b//p" for any other (#2132).
//
// The #2555 review, N1: not "before v0.44.0". A v0.44.0–v0.44.1 `create
// upload --prefix /p[/]` or `ghostship run SRC s3://b//p[/]` stored its
// chunks there too, and saved its partial manifest, under p/uploads/<id>/,
// on a timer, so one killed before the first save left only chunks. A
// v0.44.0–v0.51.1 resume stored its data there. What delete finds there
// with no manifest, or whose listing fails, may be any of those, as #2553
// says of an ancestor held rooted (heldRootedAncestors).
func rootedStoredAt(bucket, prefix, root string) string {
	to := "/" + manifest.NormalizePrefix(prefix) // the prefix it recorded, "/p"
	if bases := manifest.RootedUploadsPrefixes(prefix); len(bases) == 2 && strings.HasPrefix(root, bases[1]) {
		to = manifest.RootedPrefixStoredUnder(bases[1]) // "/p/"
	}
	return fmt.Sprintf("a release before v0.52.0 stored an upload to s3://%s/%s", bucket, to)
}

// rootedBaseOf returns the one of manifest.RootedUploadsPrefixes(prefix)
// that root, one of rootedOwnRoots, is under.
func rootedBaseOf(prefix, root string) string {
	bases := manifest.RootedUploadsPrefixes(prefix)
	for i := len(bases) - 1; i >= 0; i-- {
		if strings.HasPrefix(root, bases[i]) {
			return bases[i]
		}
	}
	return manifest.RootedUploadsPrefix(prefix)
}

// rootedListing is a listing of a rooted root (rootedOrphanRoots) of an
// upload with no manifest that failed.
type rootedListing struct {
	root string // the root whose listing failed
	err  error
}

// failedRootsAt names the roots of ls, rooted roots of an upload read under
// prefix in bucket whose listings failed, each with the release that stored
// what is there (rootedStoredAt), as "s3://b/R, where …", joined by " and ",
// and errs, their failures, joined by "; " (#2545).
func failedRootsAt(bucket, prefix string, ls []*rootedListing) (at, errs string) {
	var ats, es []string
	for _, l := range ls {
		ats = append(ats, fmt.Sprintf("s3://%s/%s, where %s", bucket, l.root, rootedStoredAt(bucket, prefix, l.root)))
		es = append(es, l.err.Error())
	}
	return strings.Join(ats, ", and "), strings.Join(es, "; ")
}

// rootedOrphanProbe is what of an upload with no manifest couldn't be listed
// under its rooted roots (probeRootedOrphan): judged once the guard has read
// the versions under the prefix (judge). #2545: each is a listing of one
// root that failed, as an upload has two of its own (rootedOwnRoots).
type rootedOrphanProbe struct {
	objects []*rootedListing // the listings of the objects there
	open    []*rootedListing // the listings of the multipart uploads open there (#2484)
}

// probeRootedOrphan lists the rooted roots (rootedOrphanRoots) of upload
// uploadID, which has no manifest of any kind under prefix and has objects
// there (#1563), for those a run of a release before v0.44.0 for s3://b//p
// stored (#2141). delete looked there only when prefix was spelled "/p", and
// the parser reads s3://b//p as p, so by either URL, or by --prefix p, it
// deleted what was under p/uploads/<id>/, said "Deletion complete!", and left
// what was under /p/uploads/<id>/ billed, that run's plaintext partial
// manifest among it (the #2472 review, I1). An object there is
// rootedOrphanError. A listing that fails is returned, to be judged, with
// open, the listing of the multipart uploads there when it failed
// (orphanState.rootedOpen, #2484).
func probeRootedOrphan(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, uploadID string,
	open []*rootedListing, read error) (*rootedOrphanProbe, error) {
	root, failed := rootHoldingObjects(ctx, c, bucket, rootedOrphanRoots(prefix, uploadID))
	if root != "" {
		return nil, rootedOrphanError(ctx, c, bucket, prefix, uploadID, root, read)
	}
	if len(failed) == 0 && len(open) == 0 {
		return nil, nil
	}
	return &rootedOrphanProbe{objects: failed, open: open}, nil
}

// judge refuses the delete of upload uploadID, which has no manifest under
// prefix, when its probe failed (probeRootedOrphan) and a version under the
// prefix, of all, records the prefix "/p" or may have been written by a
// release before v0.44.0 (olderVersionClause), as the guard refuses when it
// can't list /p/uploads/: what such a release stored of the upload there
// can't be told. It refuses on any failure but S3's refusal too. Otherwise
// it notes on w, naming the root, and the delete goes on: an upload a
// release since v0.51.0 began, in a dataset every version of which such a
// release wrote, is deleted by a role whose policy covers only p/*, as
// before. A nil p judges nothing.
//
// #2484: each listing is judged so, the objects' and the multipart
// uploads'.
//
// #2988 review, round 4: it refuses too when the upload's ID is one a
// release before v0.51.0 may have made (rootedEvidence), as only such a
// release began an upload that stored anything there. So when it goes on,
// no release stored anything of the upload there, but one before v0.51.0
// given the ID by hand in the shape since (MayPredateV051UploadID, round 5),
// and what it prints is a note: it warned that anything there wasn't
// deleted, and an open multipart upload not aborted, and the advice on a
// left reservation stops at any warning. The upload a release before v0.51.0
// was given such an ID is deleted, as v0.55.0 deleted it.
func (p *rootedOrphanProbe) judge(w io.Writer, bucket, prefix, uploadID string, all []*manifest.Manifest) error {
	if p == nil {
		return nil
	}
	if f := p.stop(bucket, uploadID, all); f != nil {
		head := fmt.Sprintf("refusing to delete upload %s: it has no manifest, and whether %s under s3://%s/%s too, "+
			"where %s, can't be told: the listing there failed", uploadID, f.what, bucket, f.l.root,
			rootedStoredAt(bucket, prefix, f.l.root))
		if f.why != "" {
			return fmt.Errorf("%s (%w), and such a release may have %s, as %s. Nothing was deleted. Allow %s, and run "+
				"delete again", head, f.l.err, f.left, f.why, f.allow)
		}
		return fmt.Errorf("%s (%w). Nothing was deleted. Fix the listing (permissions, throttling), and run delete "+
			"again", head, f.l.err)
	}
	// #2988 review, round 5, nit: the bucket, the prefix and the error, which
	// may quote a key, are written as terminalSafe writes them.
	for _, l := range p.objects {
		_, _ = fmt.Fprintln(w, terminalSafe(fmt.Sprintf("   Rooted roots:     s3://%s/%s, where %s, isn't listed: S3 "+
			"refused it (%v). Nothing of upload %s is there, unless it was put there by hand, or the upload's ID was "+
			"given by hand to a release before v0.51.0: %s", bucket, l.root, rootedStoredAt(bucket, prefix, l.root), l.err,
			uploadID, noneRootedClause(bucket, prefix))))
	}
	for _, l := range p.open {
		_, _ = fmt.Fprintln(w, terminalSafe(fmt.Sprintf("   Rooted roots:     the multipart uploads open under s3://%s/%s, "+
			"where %s, aren't listed: S3 refused it (%v). None of upload %s is open there, unless one was opened by "+
			"hand, or the upload's ID was given by hand to a release before v0.51.0: %s", bucket, l.root,
			rootedStoredAt(bucket, prefix, l.root), l.err, uploadID, noneRootedClause(bucket, prefix))))
	}
	return nil
}

// rootedStop is a failed listing of a rooted root of an upload with no
// manifest that stops its delete (rootedOrphanProbe.stop).
type rootedStop struct {
	l     *rootedListing
	what  string // what of the upload can't be told to be there
	left  string // what such a release may have left there
	allow string // the permission the listing takes
	why   string // what says such a release may have stored the upload (rootedEvidence); "" when S3 didn't refuse it
}

// stop returns the first of p's failed listings that stops a delete of
// upload uploadID in bucket, all being the versions under the prefix, or nil
// when the delete goes on past each (judge): S3 refused it, and nothing says
// a release that stored anything there stored the upload (rootedEvidence,
// #2988 review, round 4). The check after a delete's or a prune's deletes
// judges what is left of an upload by it too (removal.leftUnjudged, #3147
// review round 7), so the two can't disagree on a role whose policy covers
// only p/*.
func (p *rootedOrphanProbe) stop(bucket, uploadID string, all []*manifest.Manifest) *rootedStop {
	var fs []rootedStop
	for _, l := range p.objects {
		fs = append(fs, rootedStop{l: l, what: "objects of it are", left: "stored some",
			allow: "s3:ListBucket on the prefix " + l.root})
	}
	for _, l := range p.open {
		fs = append(fs, rootedStop{l: l, what: "multipart uploads of it are open", left: "left one open",
			allow: "s3:ListBucketMultipartUploads on the bucket " + bucket})
	}
	why := rootedEvidence(uploadID, all)
	for _, f := range fs {
		if why != "" || !isAccessDenied(f.l.err) {
			f.why = why
			return &f
		}
	}
	return nil
}

// notLookedAt prints on w, beside the delete's result, what of an upload
// with no manifest the delete couldn't look at under its rooted root, which
// the notes judge printed before the summary said (#2511 review, N5). A
// delete goes on past a listing there only when S3 refused it, and, #2988
// review, round 4, nothing says anything of the upload is there
// (rootedEvidence), so these are notes too. A nil p prints nothing.
func (p *rootedOrphanProbe) notLookedAt(w io.Writer, bucket string) {
	if p == nil {
		return
	}
	for _, l := range p.objects {
		_, _ = fmt.Fprintln(w, terminalSafe(fmt.Sprintf("   Rooted roots:     s3://%s/%s isn't listed, as S3 refused it; "+
			"nothing of the upload is there, as its ID has the shape each release since v0.51.0 makes, unless it was put "+
			"there by hand, or the ID was given by hand to a release before v0.51.0", bucket, l.root)))
	}
	for _, l := range p.open {
		_, _ = fmt.Fprintln(w, terminalSafe(fmt.Sprintf("   Rooted roots:     the multipart uploads open under s3://%s/%s "+
			"aren't listed, as S3 refused it; none of the upload is open there, as its ID has the shape each release "+
			"since v0.51.0 makes, unless one was opened by hand, or the ID was given by hand to a release before "+
			"v0.51.0", bucket, l.root)))
	}
}

// rootedOrphanError refuses the delete of upload uploadID, which has no
// manifest under prefix, when objects of it are under root, one of its
// rooted roots (rootedOrphanRoots, #2141): a run of a release before v0.44.0
// for s3://b//p stored them, or the partial manifest of one, and delete
// doesn't remove them, as nothing says what they are, or whether that run is
// still storing them, as an orphan's listing says of its roots under prefix
// (#1563). The guide says how to remove them by hand.
//
// #2529 review, round 3: a final manifest of the upload there that delete
// couldn't read was taken for none, as S3's refusal of the read is the
// not-found it wraps (manifest.RootedReadRefusedError), and the refusal named
// the removal by hand, key by key, of an upload that is complete, and that
// versions may build on. When a listing of root finds a final manifest, the
// refusal names it, and S3's refusal of its read (read, the manifest read's
// error, when the caller has it), and how to read it.
func rootedOrphanError(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, uploadID, root string,
	read error) error {
	stored := rootedStoredAt(bucket, prefix, root)
	key, err := finalManifestUnder(ctx, c, bucket, root)
	switch {
	case key != "":
		return rootedManifestThereError(bucket, prefix, uploadID, root, key, read)
	case err != nil:
		// #2549 (#2529 review 3, N1): the listing that would find its
		// manifest failed, so whether the upload is complete there can't be
		// told, and the removal by hand would remove one that may be.
		return fmt.Errorf("refusing to delete upload %s: objects of it are under s3://%s/%s, where %s, and whether its "+
			"manifest is there too can't be told: %w. Nothing was deleted. Fix the listing (permissions, throttling), and "+
			"run delete again", uploadID, bucket, root, stored,
			err)
	}
	return fmt.Errorf("refusing to delete upload %s: it has no manifest, and objects of it are under s3://%s/%s, where "+
		"%s. Delete doesn't remove an upload stored there with no manifest. Nothing was deleted. To remove them by hand, "+
		"key by key, see %s", uploadID, bucket, root, stored, pipeline.StrayPrefixRemovalGuide)
}

// rootedManifestThereError refuses the delete of upload uploadID, read
// under prefix, whose final manifest a listing of root, one of its rooted
// roots, found at key (rootedOrphanError, probeUnseenRootedManifest): the
// upload is there, and complete. read, the manifest read's error, says why
// delete didn't read it.
func rootedManifestThereError(bucket, prefix, uploadID, root, key string, read error) error {
	why := "delete couldn't read it"
	if rr := (*manifest.RootedReadRefusedError)(nil); errors.As(read, &rr) {
		why = rootedReadRefusal(bucket, root, rr)
	}
	// The #2555 review, N1: a final manifest there is one a release
	// before v0.44.0 stored, which RootedStoredBy names exactly.
	return fmt.Errorf("refusing to delete upload %s: its manifest is at s3://%s/%s, where %s, and %s. So the upload "+
		"is there, and a version built on it may be there too; nothing was deleted. Run delete with a role that may "+
		"read there: s3:GetObject on %s. %s", uploadID, bucket, key,
		manifest.RootedStoredBy(bucket, rootedBaseOf(prefix, root)), why, rootedReadGrants(bucket, prefix, root),
		rootedDryRunFirst(uploadID))
}

// rootedDryRunFirst ends each refusal whose way on is a role that may read
// under a rooted root of upload uploadID (#2994). With that read, delete
// reads a final manifest of the upload there, when one is there, and plans
// the delete of the completed upload, which nothing then refuses: run again
// with --yes, it deletes that upload. So it says to run it as a dry run
// first, and which line of the plan says the upload is complete.
func rootedDryRunFirst(uploadID string) string {
	return fmt.Sprintf("Run it as a dry run first (--dry-run). If it says `Will delete upload: %s`, it read the "+
		"upload's final manifest there: the upload is complete, and a version built on it may be there too, so don't "+
		"delete it unless you mean to remove that completed upload. Only `Will delete interrupted upload:` or `Will "+
		"delete upload with no manifest:` is of one that didn't complete", uploadID)
}

// unseenRootedManifest is a rooted root of upload uploadID, which has no
// final manifest under the prefix, as an interrupted upload or one with no
// manifest, where S3 refused delete's read of one, and the listing that
// would show there is none failed (probeUnseenRootedManifest). It is judged
// once the guard has read the versions under the prefix (judge).
type unseenRootedManifest struct {
	rootedListing
	rr *manifest.RootedReadRefusedError // the read's refusal
}

// probeUnseenRootedManifest looks for a final manifest of upload uploadID,
// which has no final manifest under prefix, under its own rooted roots
// (rootedOwnRoots), when S3 refused the read of one there (read, the
// manifest read's error, a *manifest.RootedReadRefusedError; #2988 review,
// round 3). Such a manifest is a completed upload's: a release before
// v0.44.0 stored one for s3://b//p there, and a v0.44.0–v0.51.1 resume of it
// stored objects under p/uploads/<id>/, which delete took for an abandoned
// upload's. One a listing finds refuses the delete (rootedManifestThereError),
// a refusedLoad, and no not-found, so delete takes no other way. A listing
// that fails is returned, to be judged (unseenRootedManifest.judge).
//
// Each own rooted root is listed, as the read takes none under /p//uploads/
// once S3 refused it under /p/uploads/ (manifest.RootedReadRefusedError). A
// listing that fails counts at the first root S3 refused the read under,
// and at each read after it: before it, the read found none.
func probeUnseenRootedManifest(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, uploadID string,
	read error) (*unseenRootedManifest, error) {
	var rr *manifest.RootedReadRefusedError
	if !errors.As(read, &rr) {
		return nil, nil
	}
	roots := rootedOwnRoots(prefix, uploadID)
	first := max(slices.Index(roots, rr.Root()), 0) // a root it doesn't name: each listing counts
	var unseen *unseenRootedManifest
	for i, root := range roots {
		key, err := finalManifestUnder(ctx, c, bucket, root)
		switch {
		case key != "":
			return nil, refusedLoad{rootedManifestThereError(bucket, prefix, uploadID, root, key, read)}
		case err != nil && i >= first && unseen == nil:
			unseen = &unseenRootedManifest{rootedListing{root: root, err: err}, rr}
		}
	}
	return unseen, nil
}

// judge refuses the delete of upload uploadID, read under prefix, whose
// final manifest may be at u's root, unseen, when why says it may be: what
// rootedEvidence says, as the delete of an upload with no manifest is judged
// when the listing of its objects there fails (rootedOrphanProbe.judge). It
// refuses on any failure of the listing but S3's refusal too. Otherwise it
// notes on w where it couldn't look, and that none is there, and the delete
// goes on: a role whose policy covers only p/* deletes, as before, an upload
// a release since v0.51.0 began, in a dataset only such releases wrote (the
// #2988 review, round 4). Round 3 refused that delete too, and so every
// such role's delete of an interrupted upload, or one with no manifest. The
// note isn't a warning, as no release stored a manifest of the upload there,
// but one before v0.51.0 given its ID by hand (round 5). A nil u judges
// nothing.
func (u *unseenRootedManifest) judge(w io.Writer, bucket, prefix, uploadID, why string) error {
	if u == nil {
		return nil
	}
	head := fmt.Sprintf("refusing to delete upload %s: no final manifest of it is under s3://%s/%s, but one may be under "+
		"s3://%s/%s, where %s: %s, and the listing there that would tell failed (%v)", uploadID, bucket,
		manifest.NormalizePrefix(prefix), bucket, u.root, manifest.RootedStoredBy(bucket, rootedBaseOf(prefix, u.root)),
		rootedReadRefusal(bucket, u.root, u.rr), u.err)
	switch {
	case why != "":
		return fmt.Errorf("%s. It may be there, as %s; if it is, the upload is complete, and a version built on it may "+
			"be there too. Nothing was deleted. Run delete with a role that may read there: s3:GetObject on %s, and "+
			"s3:ListBucket on the prefix %s. %s", head, why, rootedReadGrants(bucket, prefix, u.root), u.root,
			rootedDryRunFirst(uploadID))
	case !isAccessDenied(u.err):
		return fmt.Errorf("%s. Nothing was deleted. Fix the listing (permissions, throttling), and run delete again", head)
	}
	// #2988 review, round 5, nit: written as terminalSafe writes it.
	_, _ = fmt.Fprintln(w, terminalSafe(fmt.Sprintf("   Rooted roots:     s3://%s/%s, where %s: S3 refused delete's read "+
		"of a final manifest of upload %s there, and the listing there (%v). None is there, unless one was put there "+
		"by hand, or the upload's ID was given by hand to a release before v0.51.0: %s", bucket, u.root,
		rootedStoredAt(bucket, prefix, u.root), uploadID, u.err, noneRootedClause(bucket, prefix))))
	return nil
}

// rootedEvidence says why what is under the rooted roots of upload
// uploadID may be the upload's (#2988 review, round 4): a version of all,
// the versions under the prefix and, for an interrupted upload, its partial
// manifest, that records the prefix "/p" or may have been written by a
// release before v0.44.0 (olderVersionClause), or the upload's ID, which a
// release before v0.51.0 may have made (manifest.MayPredateV051UploadID).
// Only such a release began an upload that stored anything there. "" says
// nothing of the upload is there, unless a release before v0.51.0 was given
// its ID by hand in the shape each since makes (round 5).
func rootedEvidence(uploadID string, all []*manifest.Manifest) string {
	if why := olderVersionClause(all); why != "" {
		return why
	}
	if manifest.MayPredateV051UploadID(uploadID) {
		return fmt.Sprintf("its ID, %s, may be one a release before v0.51.0 made (each since makes one that ends in 16 "+
			"hex digits)", uploadID)
	}
	return ""
}

// noneRootedClause says why nothing of an upload is under its rooted roots,
// read under prefix in bucket, when rootedEvidence says nothing (#2988
// review, round 4).
func noneRootedClause(bucket, prefix string) string {
	p := manifest.NormalizePrefix(prefix)
	return fmt.Sprintf("its ID has the shape each release since v0.51.0 makes (16 hex digits after its date), and none "+
		"stores anything of an upload there; nor does a manifest under s3://%s/%s record the prefix \"/%s\" or a format a "+
		"release before v0.51.0 wrote", bucket, p, p)
}

// rootedReadRefusal says which roots S3 refused rr, the read of a manifest
// that is under root (#2553 review, I1): "there", when root is the first.
// The read looks under /p/uploads/ before /p//uploads/, and after a refusal
// of the first it reads the second but doesn't take what it finds there
// (manifest.RootedReadRefusedError), so as not to pass by the first (the
// #2553 review, round 2, N1).
func rootedReadRefusal(bucket, root string, rr *manifest.RootedReadRefusedError) string {
	refused := rr.Roots()
	if i := slices.Index(refused, root); i >= 0 {
		refused = refused[:i+1] // those read after root don't matter
	}
	at := "s3://" + bucket + "/" + strings.Join(refused, " and s3://"+bucket+"/")
	switch {
	case refused[0] == root:
		return fmt.Sprintf("S3 refused delete's read there (%v)", rr.Err)
	case !slices.Contains(refused, root):
		return fmt.Sprintf("S3 refused delete's read of %s, which it reads first, so it didn't take the one there (%v)", at, rr.Err)
	}
	return fmt.Sprintf("S3 refused delete's reads of %s (%v)", at, rr.Err)
}

// rootedReadGrants names the grants of s3:GetObject the read of a manifest
// under root, a rooted root of an upload read under prefix in bucket, takes
// (#2553 review, I1): that on its uploads prefix, and that on each the read
// looks under first, as a refusal there stops it. Under /p//uploads/ that is
// arn:aws:s3:::b//p/uploads/* and arn:aws:s3:::b//p//uploads/*.
func rootedReadGrants(bucket, prefix, root string) string {
	at := rootedBaseOf(prefix, root)
	var arns []string
	for _, base := range manifest.RootedUploadsPrefixes(prefix) {
		arns = append(arns, "arn:aws:s3:::"+bucket+"/"+base+"*")
		if base == at {
			return strings.Join(arns, " and ")
		}
	}
	return "arn:aws:s3:::" + bucket + "/" + at + "*"
}

// finalManifestUnder returns the key of a final manifest under root, the
// first a listing finds, and "" when it finds none. A listing that fails is
// the error (#2549): rootedOrphanError then says whether a manifest is there
// can't be told, not that there is none.
func finalManifestUnder(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, root string) (string, error) {
	pages := s3list.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return "", fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
		}
		for _, o := range page.Contents {
			if k := aws.ToString(o.Key); isFinalManifestName(strings.TrimPrefix(k, root)) {
				return k, nil
			}
		}
	}
	return "", nil
}
