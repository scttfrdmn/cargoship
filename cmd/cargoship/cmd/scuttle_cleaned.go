package cmd

// #2135: a scuttle of a prefix path.Join changes, x//y, deletes every object
// under x//y/, as it says it does. A direct upload before #2052 to s3://b/x//y
// stored its manifest at x//y/uploads/<id>/ and its files under the prefix
// as path.Join cleaned it, at x/y/uploads/<id>/files/…, which aren't under
// x//y/. Scuttle doesn't delete them: the cleaned prefix holds the uploads
// stored there too (#2088 review, H1), and what it deletes is what it shows
// and is confirmed. It says they stay stored and billed now, and how to
// delete them, and the budget store keeps the upload's entry open on them.

import (
	"context"
	"fmt"
	"io"
	"iter"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/dustin/go-humanize"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// keptCleaned is an upload's root under its prefix as path.Join cleaned it,
// which a sweep of another prefix leaves (cleanedRootsKept), and what it
// holds there; or err, the listing of it failing, when what it holds can't
// be told.
type keptCleaned struct {
	upload  uploadAt
	root    string
	objects map[string]listedObject
	err     error
}

// bytes is what k's objects hold.
func (k keptCleaned) bytes() int64 {
	var n int64
	for _, o := range k.objects {
		n += o.size
	}
	return n
}

// cleanedRootsKept is, for each upload whose final manifest or control
// object (isUploadControlObject: a partial manifest, as an interrupted upload
// leaves) is among keys, those of everything under prefix in bucket, that
// is stored under a prefix path.Join changes, its root under that prefix as
// path.Join cleaned it, when the sweep of prefix doesn't hold it too: x/y's
// uploads/<id>/ for x//y. A root is kept when it holds objects, and no final
// manifest or control object of its own (that of the upload stored at the
// cleaned prefix, whose files those are, #2088 review H1), or when its
// listing fails. Kept roots are sorted by upload.
func cleanedRootsKept(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix string,
	keys iter.Seq[string]) []keptCleaned {
	if prefix == "" {
		return nil // the whole bucket: every root is swept
	}
	uploads := map[uploadAt]bool{}
	for k := range keys {
		for _, c := range candidatesOfKey(k) {
			if isFinalManifestName(c.name) || isUploadControlObject(c.name) {
				uploads[c.upload] = true
			}
		}
	}
	var kept []keptCleaned
	for _, u := range slices.SortedFunc(maps.Keys(uploads), compareUploadAt) {
		cleaned := manifest.CleanedPrefix(u.prefix)
		if cleaned == "" || !manifest.IsUploadIDSegment(u.id) {
			continue
		}
		root := manifest.UploadKey(cleaned, u.id, "")
		if strings.HasPrefix(root, prefix) {
			continue // swept with the rest
		}
		objects, err := listObjectsUnder(ctx, client, bucket, []string{root})
		if err != nil {
			kept = append(kept, keptCleaned{upload: u, root: root, err: err})
			continue
		}
		if len(objects) == 0 || holdsOwnManifest(objects, uploadAt{prefix: manifest.NormalizePrefix(cleaned), id: u.id}) {
			continue
		}
		kept = append(kept, keptCleaned{upload: u, root: root, objects: objects})
	}
	return kept
}

// refuseRootedCleanedSweep refuses a scuttle of prefix in bucket, before
// anything is deleted, while an upload whose final manifest or control
// object is among keys, everything under prefix, may hold files outside it
// in the root a release before v0.44.0 stored a direct upload's files in for
// s3://b//p, when path.Join changes p (manifest.RootedCleanedRoot, #2143):
// /x/y/uploads/<id>/ for x//y.
//
// #2161 review: a v0.44.0–v0.51.1 resume of a state v0.43.1 saved for
// s3://b//x//y left the manifest under x//y/uploads/<id>/, recording
// "/x//y", and the files under /x/y/uploads/<id>/files/, which neither the
// sweep nor cleanedRootsKept lists. A scuttle of x//y deleted the manifest,
// named nothing it left, closed the upload's budget entry, and exited 0,
// with the files billed and nothing naming them. It refuses such an upload,
// as delete and dataset prune do (#2141), rather than naming the root and
// keeping the entry open as for x/y/uploads/<id>/ (#2135, #2150): `budget
// reconcile` keeps an entry open only on what x/y/uploads/<id>/ holds
// (holdCleanedRoots), so it would close the entry as gone while the files
// there stayed billed. The way forward is to scuttle that root first.
//
// The root is listed for each upload whose prefix path.Join changes. One
// whose manifest can be read and records another prefix than "/p" isn't
// refused: what is there is another upload's. One whose manifest can't be
// read, or has no final manifest under prefix, is, while the root holds
// objects or S3 refuses the listing: nothing tells whose they are.
func refuseRootedCleanedSweep(ctx context.Context, client reconcileClient, bucket, prefix string, keys iter.Seq[string]) error {
	if prefix == "" {
		return nil // the whole bucket: every root is swept
	}
	listing := map[string]listedObject{}
	uploads := map[uploadAt]bool{}
	for k := range keys {
		listing[k] = listedObject{}
		for _, c := range candidatesOfKey(k) {
			if isFinalManifestName(c.name) || isUploadControlObject(c.name) {
				uploads[c.upload] = true
			}
		}
	}
	var held, roots []string
	for _, u := range slices.SortedFunc(maps.Keys(uploads), compareUploadAt) {
		rooted := "/" + u.prefix
		root := manifest.RootedCleanedRoot(rooted, u.id)
		if u.prefix == "" || root == "" || strings.HasPrefix(root, prefix) {
			continue
		}
		out, listErr := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root),
			MaxKeys: aws.Int32(1)})
		if listErr == nil && len(out.Contents) == 0 {
			continue
		}
		if listErr != nil {
			listErr = fmt.Errorf("list s3://%s/%s: %w", bucket, root, listErr)
		}
		var (
			why string
			m   *manifest.Manifest
			err error
		)
		key, ok := plaintextManifestIn(listing, u)
		if ok {
			m, err = readListedManifest(ctx, client, bucket, key, u.id)
		}
		switch {
		case !ok:
			why = fmt.Sprintf("upload %s, of which no final manifest under the prefix can be read to tell whether it records the "+
				"prefix %q, %s", u.id, rooted, unreadRootedFiles(bucket, rooted, root, listErr))
		case err != nil:
			why = fmt.Sprintf("upload %s, whose manifest %q can't be read to tell whether it records the prefix %q (%v), %s", u.id,
				"s3://"+bucket+"/"+key, rooted, err, unreadRootedFiles(bucket, rooted, root, listErr))
		case manifest.IsRootedPrefix(m.Prefix) && manifest.NormalizePrefix(m.Prefix) == u.prefix:
			why = fmt.Sprintf("upload %s, whose manifest %s", u.id, heldRootedClauseAt(bucket, m.Bucket, m.Prefix, u.id, root, listErr))
		default:
			continue // another prefix than "/p": what is there is another upload's
		}
		held, roots = append(held, why), append(roots, root)
	}
	if len(held) == 0 {
		return nil
	}
	var first []string
	for _, r := range roots {
		first = append(first, "cargoship scuttle --bucket "+shellArg(bucket)+" --prefix "+shellArg(r))
	}
	return fmt.Errorf("refusing to scuttle s3://%s/%s: %s. Scuttle deletes only what is under the prefix, so it would delete the "+
		"manifest that names them, leave them billed, and close the upload's budget entry (#2141, #2143). Nothing was deleted. "+
		"Scuttle that root first, then this prefix: %s", bucket, prefix, strings.Join(held, "; "), strings.Join(first, "; "))
}

// unreadRootedFiles says, for refuseRootedCleanedSweep, of an upload whose
// manifest can't tell whether it records rooted, the prefix "/p", what root,
// manifest.RootedCleanedRoot of it, holds: objects, or listErr, the listing
// of it that failed.
func unreadRootedFiles(bucket, rooted, root string, listErr error) string {
	if listErr != nil {
		return fmt.Sprintf("and the listing of s3://%s/%s, where a release before v0.44.0 stored a direct upload's files for "+
			"s3://%s/%s, failed (%v), so they may be there", bucket, root, bucket, rooted, listErr)
	}
	return fmt.Sprintf("and objects are under s3://%s/%s, where a release before v0.44.0 stored a direct upload's files for "+
		"s3://%s/%s, under the prefix with its // or . or .. collapsed (#2143)", bucket, root, bucket, rooted)
}

// holdsOwnManifest reports whether objects hold a final manifest or control
// object of upload at, directly in its root.
func holdsOwnManifest(objects map[string]listedObject, at uploadAt) bool {
	for k := range objects {
		for _, c := range candidatesOfKey(k) {
			if c.upload == at && (isFinalManifestName(c.name) || isUploadControlObject(c.name)) {
				return true
			}
		}
	}
	return false
}

// sweptCleaned is what a sweep's budget record counts of the files kept
// under the prefix cleaned (listBeforeSweep): cleaned is the files of each
// upload its manifest records there, all of them (cleanedFileKeys), with the
// copies of its files a resume kept there (#2165), and
// excluded why each upload whose files there it can't tell is left out.
type sweptCleaned struct {
	cleaned  map[uploadAt]cleanedFiles
	excluded map[uploadAt]string
}

// bindKeptCleaned reads, for each root of kept (cleanedRootsKept), the
// manifest of its upload that before, the sweep's listing, holds, and gives
// the files it records there, all or none, as a delete counts them (#2110),
// with the copies of its files there.
// An upload is excluded when its manifest can't be read, or records a key it
// can't count (whyUncountable): the objects kept there may be its own, and a
// record without them would close what is stored, which errs low. One whose
// root's listing failed is bound as the others are: the record lists that
// root again after the sweep, and leaves the upload out when that fails too
// (listCleaned).
//
// #2165: a resume with #2052 of a direct upload before it stores the files
// again under the prefix as typed, so its manifest records none there. It
// keeps the stopped run's copies of them there, and the objects its sweep of
// the upload's files/ root there keeps by its rule (manifest.CleanedLeftoverOf,
// #2111, #2125), and books them. Such an upload was skipped, as one with
// none of its own there, so the record found nothing of it left, and closed
// its entry whole while they stay billed, which errs low. Each direct upload
// is bound now with the copies of its files there (cleanedCopyKeys) and that
// root (cleanedFiles.swept), as a delete binds one (withCleanedCopies), so
// that the record counts what is left there as a delete's does
// (deletionRecord.sweptKept). The sweep deletes nothing there. #2165 review,
// N1: so is one no resume touched, a direct upload before #2052 whose
// manifest records its files there. When they are gone while its files/
// root holds an object the sweep's rule counts, the record counts that
// object left, and, with none of the upload's data deleted, records nothing:
// the entry stays open as it is, as `budget reconcile` holds it while the
// root holds anything (holdCleanedRoots), which errs high. It closed whole.
func bindKeptCleaned(ctx context.Context, client reconcileClient, bucket string, before map[string]listedObject,
	kept []keptCleaned) sweptCleaned {
	var s sweptCleaned
	exclude := func(u uploadAt, why string) {
		if s.excluded == nil {
			s.excluded = map[uploadAt]string{}
		}
		s.excluded[u] = why
	}
	for _, k := range kept {
		u := k.upload
		held := fmt.Sprintf("its root under the prefix cleaned, %q, holds %s", "s3://"+bucket+"/"+k.root, counted(len(k.objects), "object", "objects"))
		if k.err != nil {
			held = fmt.Sprintf("its root under the prefix cleaned, %q, can't be listed (%v), and may hold objects", "s3://"+bucket+"/"+k.root, k.err)
		}
		key, ok := plaintextManifestIn(before, u)
		if !ok {
			exclude(u, held+", which a direct upload before v0.52.0 stored its files in, and no manifest of it that can be read tells "+
				"which are its own")
			continue
		}
		m, err := readListedManifest(ctx, client, bucket, key, u.id)
		if err != nil {
			exclude(u, fmt.Sprintf("%s, which a direct upload before v0.52.0 stored its files in, and the manifest that tells which are its own "+
				"can't be read (%v)", held, err))
			continue
		}
		files, bad := cleanedFileKeys(m, u.prefix, u.id, k.root)
		if bad != "" {
			exclude(u, fmt.Sprintf("%s, and its manifest %q records a file at %q, which %s",
				held, "s3://"+bucket+"/"+key, bad, whyUncountable(u.prefix, u.id, k.root, bad, m)))
			continue
		}
		if len(files) == 0 && len(m.Chunks) > 0 {
			continue // none of its own there, and none of a chunked upload's copies (uploadCleanedCopies), as for a delete
		}
		// #2165: with the copies of its files a resume kept there, which it
		// booked (#2126), as a delete counts them (withCleanedCopies).
		copies := map[string]bool{}
		for c := range cleanedCopyKeys(m, u.prefix, k.root) {
			files[c], copies[c] = true, true
		}
		if s.cleaned == nil {
			s.cleaned = map[uploadAt]cleanedFiles{}
		}
		s.cleaned[u] = cleanedFiles{root: k.root, at: uploadAt{prefix: manifest.NormalizePrefix(manifest.CleanedPrefix(u.prefix)), id: u.id},
			files: files, swept: manifest.CleanedFilesRoot(u.prefix, u.id), copies: copies}
	}
	return s
}

// plaintextManifestIn is the key of upload u's plaintext final manifest that
// listing holds, in the order the readers look for one (plaintextManifestRank).
func plaintextManifestIn(listing map[string]listedObject, u uploadAt) (string, bool) {
	for _, lp := range manifest.UploadsPrefixes(u.prefix) {
		for _, name := range []string{manifest.ManifestFileNameGZ, manifest.ManifestFileName} {
			if k := lp + u.id + "/" + name; hasKey(listing, k) {
				return k, true
			}
		}
	}
	return "", false
}

// hasKey reports whether listing holds key.
func hasKey(listing map[string]listedObject, key string) bool {
	_, ok := listing[key]
	return ok
}

// printKeptCleaned says on w what a scuttle of a prefix leaves stored of
// kept, its uploads' roots under the prefix cleaned, and the scuttle of each
// root that deletes it, to run first. #2150 review, M1: the upload's
// manifest under the prefix is what names its files there. Once the scuttle
// deletes it, nothing does. A scuttle of the root first leaves the manifest,
// and the scuttle of the prefix then closes the entry itself. One after it
// records its deletion under the prefix cleaned, which closes no entry
// recorded at the upload's location (cost.AccrualDeletion.Location), so,
// with a budget store, it names the reconcile at that location that closes
// the entry then. Until then `budget reconcile --apply` keeps the entry
// open, unmeasured, while the root holds objects (holdCleanedRoots, #2136),
// where it closed the entry as gone while they stayed billed. #2150 review,
// N2: each argument is quoted as a shell takes it (shellArg).
func printKeptCleaned(w io.Writer, bucket string, kept []keptCleaned, budget bool) {
	if len(kept) == 0 {
		return
	}
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	p("⚠️  Stored outside the prefix, so scuttle doesn't delete them: a direct upload before v0.52.0 to a prefix with an\n")
	p("   interior // or a . or .. segment stored its files under the prefix with those collapsed. Each is billed still:\n")
	named := false
	for _, k := range kept {
		location := cost.UploadLocation(bucket, k.upload.prefix)
		if k.err != nil {
			p("   - upload %q (%s): its root s3://%s/%s can't be listed: %v\n", k.upload.id, location, bucket, k.root, k.err)
			continue
		}
		p("   - upload %q (%s): %s (%s) under s3://%s/%s\n", k.upload.id, location,
			counted(len(k.objects), "object", "objects"), humanize.Bytes(uint64(k.bytes())), bucket, k.root)
		p("     To delete them, before this scuttle: cargoship scuttle --bucket %s --prefix %s\n", shellArg(bucket), shellArg(k.root))
		if budget {
			p("     After it: that scuttle, then cargoship budget reconcile --location %s --apply\n", shellArg(location))
		}
		named = true
	}
	if named {
		p("   Scuttle each root first: once this scuttle deletes an upload's manifest, nothing names its files there.\n")
		if budget {
			p("   This scuttle then closes each upload's budget entry. After it, `cargoship budget reconcile --apply` keeps an\n")
			p("   upload's entry open while its root there holds objects, and closes it once that root's scuttle deletes them.\n")
		}
	}
	p("\n")
}

// leftStoredLine is what a scuttle's summary says it left stored of kept,
// or "" when it left nothing there.
func leftStoredLine(kept []keptCleaned) string {
	var objects, uploads, unlisted int
	var size int64
	for _, k := range kept {
		if k.err != nil {
			unlisted++
			continue
		}
		objects += len(k.objects)
		size += k.bytes()
		uploads++
	}
	var parts []string
	if uploads > 0 {
		parts = append(parts, fmt.Sprintf("%s (%s) of %s, under the prefix with its // or . or .. collapsed (see above)",
			counted(objects, "object", "objects"), humanize.Bytes(uint64(size)), counted(uploads, "upload", "uploads")))
	}
	if unlisted > 0 {
		more := ""
		if uploads > 0 {
			more = " more"
		}
		parts = append(parts, fmt.Sprintf("%d%s %s root there can't be listed", unlisted, more, plural(unlisted, "upload's", "uploads'")))
	}
	return strings.Join(parts, "; ")
}

// counted is n, then one for n of 1, else many: "1 object", "2 objects".
func counted(n int, one, many string) string {
	return fmt.Sprintf("%d %s", n, plural(n, one, many))
}
