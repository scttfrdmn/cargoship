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
	_, _ = fmt.Fprintf(w, "   Not deleted:      %d object(s) under s3://%s/%s/uploads/%s/ the manifest doesn't name. A release "+
		"before v0.44.0 stored this upload's files there, and the uploads to s3://%s/%s too, so they may be another's; "+
		"if they are this one's, remove them by hand (%s):\n", len(kept), bucket, root, uploadID, bucket, root,
		pipeline.StrayPrefixRemovalGuide)
	for i, k := range kept {
		if i == 10 {
			_, _ = fmt.Fprintf(w, "     ... and %d more\n", len(kept)-10)
			break
		}
		_, _ = fmt.Fprintf(w, "     - s3://%s/%s\n", bucket, k)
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
// #2572 review, (b)).
func notStoredError(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, uploadID string, open *rootedListing,
	notFound error) error {
	root, err := rootHoldingObjects(ctx, c, bucket, rootedOrphanRoots(prefix, uploadID))
	switch {
	case err == nil && root != "":
		return rootedOrphanError(ctx, c, bucket, prefix, uploadID, root, notFound)
	case err != nil:
		return fmt.Errorf("no manifest is stored for upload %s under s3://%s/%s, and nothing else is stored under its "+
			"uploads/%s/; whether anything is stored under s3://%s/%s, where a release before v0.44.0 stored an upload to "+
			"s3://%s//%s, can't be told (%v); check the upload ID and the prefix (%w)", uploadID, bucket, prefix, uploadID,
			bucket, root, bucket, manifest.NormalizePrefix(prefix), err, notFound)
	}
	if err := cleanedNotStoredError(ctx, c, bucket, prefix, uploadID, notFound); err != nil {
		return err
	}
	if open != nil { // #2484
		return fmt.Errorf("no manifest is stored for upload %s under s3://%s/%s, and nothing else is stored under its "+
			"uploads/%s/; whether a multipart upload of it is open under s3://%s/%s, where a release before v0.44.0 "+
			"stored an upload to s3://%s//%s, can't be told (%v); check the upload ID and the prefix (%w)", uploadID,
			bucket, prefix, uploadID, bucket, open.root, bucket, manifest.NormalizePrefix(prefix), open.err, notFound)
	}
	return fmt.Errorf("no manifest is stored for upload %s under s3://%s/%s, and nothing else is stored under its uploads/%s/; "+
		"check the upload ID and the prefix (%w)", uploadID, bucket, prefix, uploadID, notFound)
}

// cleanedNotStoredError is notStoredError for upload uploadID when objects
// are stored under its root under prefix as path.Join cleaned it
// (cleanedUploadRoot), or whether any are can't be told; nil otherwise (the
// #2572 review, (b)). A direct run of a release before v0.52.0 to a prefix
// with a // or a . or .. segment stores nothing under its uploads/<id>/
// until it first saves its partial manifest, and its files there, so one
// that stopped before that left only them; and so did a delete of such an
// upload by an earlier release (#2568). The error said "nothing else is
// stored" of the upload, and to check the upload ID and the prefix, which
// were right. No manifest binds the objects to the upload, so delete names
// them and deletes nothing.
func cleanedNotStoredError(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, uploadID string,
	notFound error) error {
	root := cleanedUploadRoot(prefix, uploadID)
	if root == "" {
		return nil
	}
	at, err := rootHoldingObjects(ctx, c, bucket, []string{root})
	switch {
	case err != nil:
		return fmt.Errorf("no manifest is stored for upload %s under s3://%s/%s, and nothing else is stored under its "+
			"uploads/%s/; whether anything is stored under s3://%s/%s, where a direct upload of a release from v0.31.0 to "+
			"v0.51.1 to s3://%s/%s stored its files, can't be told (%v); check the upload ID and the prefix (%w)", uploadID,
			bucket, prefix, uploadID, bucket, root, bucket, prefix, err, notFound)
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
	for _, k := range manifest.RootedManifestObjectKeys(prefix, uploadID) {
		if !files[k] {
			rd.manifests = append(rd.manifests, k)
		}
	}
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
		pages := s3.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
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

// rootedListingError is the guard's refusal when the listing of base, the
// RootedUploadsPrefix of the prefix, fails (#2141): whether a version stored
// there builds on upload uploadID can't be told, and no flag overrides that,
// as none overrides a failed listing under the prefix (#1026). why is the
// rootedListingTrigger that made the guard list there (#2472 review, N5).
func rootedListingError(bucket, base, uploadID, why string, err error) error {
	return fmt.Errorf("refusing to delete upload %s: a version stored under s3://%s/%s, where a release before v0.44.0 "+
		"stored an upload to s3://%s/%s, may build on it, as %s, and the listing there failed (%w). Nothing was "+
		"deleted. Allow s3:ListBucket on the prefix %s, and run delete again",
		uploadID, bucket, base, bucket, strings.TrimSuffix(base, "/uploads/"), why, err, base)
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
// a partial one that records another upload ID (readPartialManifests), and
// one whose read S3 refused (#2543). A listing that fails is
// rootedListingError, naming why, the rootedListingTrigger.
func readRootedManifests(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, uploadID, why string,
	known []string) (finals, partials []*manifest.Manifest, unreadable []unreadableManifest, err error) {
	final, interrupted, err := listRootedUploadIDs(ctx, s3Client, bucket, prefix)
	if err != nil {
		return nil, nil, nil, rootedListingError(bucket, manifest.RootedUploadsPrefix(prefix), uploadID, why, err)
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
		m, err := manifest.DownloadRootedPartialManifest(ctx, s3Client, kmsClient, bucket, prefix, id)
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
// release stored a direct upload's files in (manifest.RootedUploadRoots). It
// is nil at a bucket root.
func rootedOrphanRoots(prefix, uploadID string) []string {
	p := manifest.NormalizePrefix(prefix)
	if p == "" {
		return nil
	}
	return manifest.RootedUploadRoots(&manifest.Manifest{UploadID: uploadID, Prefix: "/" + p})
}

// rootedListing is a listing of a rooted root (rootedOrphanRoots) of an
// upload with no manifest that failed.
type rootedListing struct {
	root string // the root whose listing failed
	err  error
}

// rootedOrphanProbe is what of an upload with no manifest couldn't be listed
// under its rooted roots (probeRootedOrphan): judged once the guard has read
// the versions under the prefix (judge).
type rootedOrphanProbe struct {
	objects *rootedListing // the listing of the objects there
	open    *rootedListing // the listing of the multipart uploads open there (#2484)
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
	open *rootedListing) (*rootedOrphanProbe, error) {
	p := &rootedOrphanProbe{open: open}
	root, err := rootHoldingObjects(ctx, c, bucket, rootedOrphanRoots(prefix, uploadID))
	switch {
	case err != nil:
		p.objects = &rootedListing{root: root, err: err}
	case root != "":
		return nil, rootedOrphanError(ctx, c, bucket, prefix, uploadID, root, nil)
	}
	if p.objects == nil && p.open == nil {
		return nil, nil
	}
	return p, nil
}

// judge refuses the delete of upload uploadID, which has no manifest under
// prefix, when its probe failed (probeRootedOrphan) and a version under the
// prefix, of all, records the prefix "/p" or may have been written by a
// release before v0.44.0 (olderVersionClause), as the guard refuses when it
// can't list /p/uploads/: what such a release stored of the upload there
// can't be told. It refuses on any failure but S3's refusal too. Otherwise
// it warns on w, naming the root, and the delete goes on: a dataset every
// version of which a release since v0.51.0 wrote is deleted by a role whose
// policy covers only p/*, as before. A nil p judges nothing.
//
// #2484: each listing is judged so, the objects' and the multipart
// uploads'; the warning for the second says that one open there isn't
// aborted, and is billed.
func (p *rootedOrphanProbe) judge(w io.Writer, bucket, prefix, uploadID string, all []*manifest.Manifest) error {
	if p == nil {
		return nil
	}
	p0 := manifest.NormalizePrefix(prefix)
	type failed struct {
		l     *rootedListing
		what  string // what of the upload can't be told to be there
		left  string // what such a release may have left there
		allow string // the permission the listing takes
	}
	var fs []failed
	if l := p.objects; l != nil {
		fs = append(fs, failed{l, "objects of it are", "stored some", "s3:ListBucket on the prefix " + l.root})
	}
	if l := p.open; l != nil {
		fs = append(fs, failed{l, "multipart uploads of it are open", "left one open",
			"s3:ListBucketMultipartUploads on the bucket " + bucket})
	}
	why := olderVersionClause(all)
	for _, f := range fs {
		head := fmt.Sprintf("refusing to delete upload %s: it has no manifest, and whether %s under s3://%s/%s too, "+
			"where a release before v0.44.0 stored an upload to s3://%s//%s, can't be told: the listing there failed",
			uploadID, f.what, bucket, f.l.root, bucket, p0)
		switch {
		case why != "":
			return fmt.Errorf("%s (%w), and such a release may have %s, as %s. Nothing was deleted. Allow %s, and run "+
				"delete again", head, f.l.err, f.left, why, f.allow)
		case !isAccessDenied(f.l.err):
			return fmt.Errorf("%s (%w). Nothing was deleted. Fix the listing (permissions, throttling), and run delete "+
				"again", head, f.l.err)
		}
	}
	if l := p.objects; l != nil {
		_, _ = fmt.Fprintf(w, "⚠️  Upload %s has no manifest, and S3 refused the listing of s3://%s/%s, where a release "+
			"before v0.44.0 stored an upload to s3://%s//%s (%v). No version under s3://%s/%s was written by such a "+
			"release, so nothing of it is likely there; anything that is isn't deleted. To look, allow s3:ListBucket on "+
			"the prefix %s\n", uploadID, bucket, l.root, bucket, p0, l.err, bucket, p0, l.root)
	}
	if l := p.open; l != nil {
		_, _ = fmt.Fprintf(w, "⚠️  Upload %s has no manifest, and S3 refused the listing of the multipart uploads open "+
			"under s3://%s/%s, where a release before v0.44.0 stored an upload to s3://%s//%s (%v). No version under "+
			"s3://%s/%s was written by such a release, so none of it is likely open there; one that is isn't aborted, "+
			"and S3 bills its parts until it is. To look, allow s3:ListBucketMultipartUploads on the bucket %s\n",
			uploadID, bucket, l.root, bucket, p0, l.err, bucket, p0, bucket)
	}
	return nil
}

// notLookedAt prints on w, beside the delete's result, what of an upload
// with no manifest the delete couldn't look at under its rooted root, which
// the warnings judge printed before the summary said (#2511 review, N5). A
// delete goes on past a listing there only when S3 refused it. A nil p
// prints nothing.
func (p *rootedOrphanProbe) notLookedAt(w io.Writer, bucket string) {
	if p == nil {
		return
	}
	if l := p.objects; l != nil {
		_, _ = fmt.Fprintf(w, "   Not looked at:    s3://%s/%s: S3 refused the listing of the objects there, so anything "+
			"of the upload there isn't deleted\n", bucket, l.root)
	}
	if l := p.open; l != nil {
		_, _ = fmt.Fprintf(w, "   Not looked at:    s3://%s/%s: S3 refused the listing of the multipart uploads there, so "+
			"one open there isn't aborted, and S3 bills its parts until it is\n", bucket, l.root)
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
	p := manifest.NormalizePrefix(prefix)
	if key := finalManifestUnder(ctx, c, bucket, root); key != "" {
		why := "delete couldn't read it"
		if rr := (*manifest.RootedReadRefusedError)(nil); errors.As(read, &rr) {
			why = fmt.Sprintf("S3 refused delete's read there (%v)", rr.Err)
		}
		return fmt.Errorf("refusing to delete upload %s: its manifest is at s3://%s/%s, where a release before v0.44.0 "+
			"stored an upload to s3://%s//%s, and %s. So the upload is there, and a version built on it may be there "+
			"too; nothing was deleted. Run delete with a role that may read there: s3:GetObject on arn:aws:s3:::%s/%s*",
			uploadID, bucket, key, bucket, p, why, bucket, manifest.RootedUploadsPrefix(prefix))
	}
	return fmt.Errorf("refusing to delete upload %s: it has no manifest, and objects of it are under s3://%s/%s, where a "+
		"release before v0.44.0 stored an upload to s3://%s//%s. Delete doesn't remove an upload stored there with no "+
		"manifest. Nothing was deleted. To remove them by hand, key by key, see %s",
		uploadID, bucket, root, bucket, p, pipeline.StrayPrefixRemovalGuide)
}

// finalManifestUnder returns the key of a final manifest under root, the
// first a listing finds, and "" when it finds none or fails. A failure
// leaves rootedOrphanError's refusal as it was, which still deletes nothing.
func finalManifestUnder(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, root string) string {
	pages := s3.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return ""
		}
		for _, o := range page.Contents {
			if k := aws.ToString(o.Key); isFinalManifestName(strings.TrimPrefix(k, root)) {
				return k
			}
		}
	}
	return ""
}
