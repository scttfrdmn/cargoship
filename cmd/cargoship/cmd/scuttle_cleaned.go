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
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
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

// refuseRootedSweep refuses a scuttle of prefix in bucket, before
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
// #2141 (c): and the root such a release stored the upload itself in,
// /p/uploads/<id>/ (/p//uploads/<id>/ for its sync of s3://b//p/, and
// /x//y/uploads/<id>/ for x//y), where a v0.44.0–v0.51.1 resume of its state
// stored the data, its manifest under p/uploads/<id>/. A scuttle of p
// deleted that manifest, left the data billed with nothing naming it, closed
// the entry whole, and exited 0. It is refused the same way now, naming the
// root and the objects found there.
//
// The roots are those of each upload with a prefix (rootedOrphanRoots),
// each not under the prefix swept, found by a listing of each base once
// (listRootedSweepBase). One whose manifest can be read and records another
// prefix than "/p" isn't refused: what is there is another upload's. One
// whose manifest can't be read, or has no final manifest under prefix, is,
// while a root holds objects or S3 refuses the listing: nothing tells whose
// they are (rootedSweepHeld).
func refuseRootedSweep(ctx context.Context, client reconcileClient, read sweepManifests, bucket, prefix string,
	keys iter.Seq[string]) error {
	held, first := rootedSweepHeld(ctx, client, read, bucket, prefix, keys)
	if len(held) == 0 {
		return nil
	}
	return fmt.Errorf("refusing to scuttle s3://%s/%s: %s. Scuttle deletes only what is under the prefix, so it would delete the "+
		"manifest that names them, leave them billed, and close the upload's budget entry (#2141, #2143). Nothing was deleted. "+
		"Scuttle that root first, then this prefix: %s", bucket, prefix, held, first)
}

// refuseRootedPurge is refuseRootedSweep for `ghostship scuttle
// --purge-data`, of keys, everything under prefix, a writer's data prefix.
// #2141 (c): the purge deleted the manifest of an upload stored there whose
// data a rooted root holds, left the data billed with nothing naming it,
// closed the entry whole, and exited 0, as scuttle did. done says what the
// scuttle did before it refused.
func refuseRootedPurge(ctx context.Context, client reconcileClient, read sweepManifests, bucket, prefix string, keys []string,
	done string) error {
	held, first := rootedSweepHeld(ctx, client, read, bucket, prefix, slices.Values(keys))
	if len(held) == 0 {
		return nil
	}
	return fmt.Errorf("refusing to purge s3://%s/%s: %s. The purge deletes only what is under the writer's data prefix, so it "+
		"would delete the manifest that names them, leave them billed, and close the upload's budget entry (#2141). Nothing was "+
		"deleted, and %s. Scuttle that root first, then re-run this purge: %s", bucket, prefix, held, done, first)
}

// rootedSweepHeld returns, for refuseRootedSweep and refuseRootedPurge,
// what holds a sweep of prefix, everything under which is keys, joined with
// "; ", and the scuttles of the roots that hold it, to run first, or "" for
// none.
//
// An upload is judged by the manifest restore reads, decrypted with the
// caller's own KMS access, or, for an interrupted upload, by its partial
// manifest (readSweptManifest). #2141 (c) review: under a policy whose
// s3:ListBucket is limited to the prefix as typed, every root is denied, so
// an encrypted or interrupted upload that nothing was read of was refused
// whatever it recorded.
func rootedSweepHeld(ctx context.Context, client reconcileClient, read sweepManifests, bucket, prefix string,
	keys iter.Seq[string]) (held, first string) {
	if prefix == "" {
		return "", "" // the whole bucket: every root is swept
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
	var heldBy, heldAt []string
	bases := map[string]rootedSweepBase{}
	for _, u := range slices.SortedFunc(maps.Keys(uploads), compareUploadAt) {
		if u.prefix == "" {
			continue
		}
		rooted := "/" + u.prefix
		type found struct {
			root    string
			objects []string // the first keys listed there
			more    bool     // and more are there
			listErr error
		}
		var at []found
		for _, root := range rootedOrphanRoots(u.prefix, u.id) {
			if strings.HasPrefix(root, prefix) {
				continue // swept with the rest
			}
			base := strings.TrimSuffix(root, u.id+"/")
			l, ok := bases[base]
			if !ok {
				l = listRootedSweepBase(ctx, client, bucket, base)
				bases[base] = l
			}
			if l.err == nil && !l.ids[u.id] {
				continue // nothing there
			}
			out, listErr := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root),
				MaxKeys: aws.Int32(rootedSweepNamed + 1)})
			if listErr != nil {
				at = append(at, found{root: root, listErr: fmt.Errorf("list s3://%s/%s: %w", bucket, root, listErr)})
				continue
			}
			if len(out.Contents) == 0 {
				continue
			}
			f := found{root: root, more: len(out.Contents) > rootedSweepNamed || aws.ToBool(out.IsTruncated)}
			for _, o := range out.Contents[:min(len(out.Contents), rootedSweepNamed)] {
				f.objects = append(f.objects, aws.ToString(o.Key))
			}
			at = append(at, f)
		}
		if len(at) == 0 {
			continue
		}
		sm := readSweptManifest(ctx, client, read, bucket, listing, u)
		var named string // a key the manifest names under a rooted root
		if sm.m != nil {
			named = sweptRootedKey(sm.m, bucket, rootedOrphanRoots(u.prefix, u.id))
			if named == "" && !recordsRootedPrefix(sm.m, u.prefix) {
				continue // another prefix than "/p", and no key there: what is there is another upload's
			}
		}
		for _, f := range at {
			var why string
			switch {
			case sm.m == nil && sm.err == nil:
				why = fmt.Sprintf("upload %s, of which no manifest or partial manifest under the prefix can be read to tell "+
					"whether it records the prefix %q, %s", u.id, rooted, unreadRootedFiles(bucket, u.prefix, f.root, f.listErr))
			case sm.err != nil:
				why = fmt.Sprintf("upload %s, whose %s %q can't be read to tell whether it records the prefix %q (%v), %s",
					u.id, sm.what, "s3://"+bucket+"/"+sm.key, rooted, sm.err, unreadRootedFiles(bucket, u.prefix, f.root, f.listErr))
			case recordsRootedPrefix(sm.m, u.prefix):
				why = fmt.Sprintf("upload %s, whose %s %s", u.id, sm.what, heldRootedClauseAt(bucket, sm.m.Bucket, sm.m.Prefix, u.id,
					f.root, f.listErr))
			default:
				why = fmt.Sprintf("upload %s, whose %s records the prefix %q but names s3://%s/%s, %s", u.id, sm.what, sm.m.Prefix,
					bucket, named, unreadRootedFiles(bucket, u.prefix, f.root, f.listErr))
			}
			// A scuttle of the root lists it too, so the way forward is a
			// grant: either tells whose the objects are.
			var grants []string
			if isAccessDenied(f.listErr) {
				grants = append(grants, "s3:ListBucket on the prefix "+strings.TrimSuffix(f.root, u.id+"/"))
			}
			if sm.sealed && isAccessDenied(sm.err) {
				grants = append(grants, "kms:Decrypt on the KMS key its "+sm.what+" is sealed under")
			}
			if len(grants) > 0 {
				why += " (allow " + strings.Join(grants, ", or ") + ", to tell)"
			}
			heldBy, heldAt = append(heldBy, why+rootedSweepObjects(bucket, f.objects, f.more)), append(heldAt, f.root)
		}
	}
	scuttles := make([]string, len(heldAt))
	for i, r := range heldAt {
		scuttles[i] = "cargoship scuttle --bucket " + shellArg(bucket) + " --prefix " + shellArg(r)
	}
	return strings.Join(heldBy, "; "), strings.Join(scuttles, "; ")
}

// rootedSweepNamed is how many of the objects under a root
// refuseRootedSweep refuses for it names.
const rootedSweepNamed = 10

// sweepManifests reads, for rootedSweepHeld, what a plaintext final
// manifest in the listing doesn't tell of an upload: its final manifest as
// restore reads it, an encrypted one decrypted (final), and an interrupted
// upload's partial manifest, decrypted when it is encrypted (partial). A nil
// one reads nothing.
type sweepManifests struct {
	final   func(ctx context.Context, bucket string, u uploadAt) (*manifest.Manifest, error)
	partial func(ctx context.Context, bucket string, u uploadAt) (*manifest.Manifest, error)
}

// s3SweepManifests is sweepManifests through client and kmsClient: the
// final manifest by manifest.DownloadFromS3WithOptions, as restore reads it
// (readUploadManifest), and the partial one as delete does
// (readPartialManifests), which must record the upload's ID.
func s3SweepManifests(client *s3.Client, kmsClient *kms.Client) sweepManifests {
	return sweepManifests{
		final: func(ctx context.Context, bucket string, u uploadAt) (*manifest.Manifest, error) {
			m, _, err := manifest.DownloadFromS3WithOptions(ctx, client, kmsClient, bucket, u.prefix, u.id, manifest.DownloadOptions{})
			return m, err
		},
		partial: func(ctx context.Context, bucket string, u uploadAt) (*manifest.Manifest, error) {
			m, err := manifest.DownloadPartialManifestFromS3WithDecryption(ctx, client, kmsClient, bucket, u.prefix, u.id)
			if err == nil && m.UploadID != u.id {
				return nil, &manifest.UploadIDMismatchError{Requested: u.id, Recorded: m.UploadID}
			}
			return m, err
		},
	}
}

// sweptManifest is what readSweptManifest read of an upload: m, from key,
// its final manifest or its partial one (what), sealed when it is
// encrypted, or err, the read of it that failed. m and err are both nil
// when the listing holds neither.
type sweptManifest struct {
	m      *manifest.Manifest
	what   string
	key    string
	sealed bool
	err    error
}

// readSweptManifest reads, for rootedSweepHeld, the manifest upload u is
// judged by: an encrypted final manifest in listing first, as restore reads
// one, then a plaintext one, then, for an interrupted upload, its partial
// manifest.
func readSweptManifest(ctx context.Context, client reconcileClient, read sweepManifests, bucket string,
	listing map[string]listedObject, u uploadAt) sweptManifest {
	readWith := func(f func(context.Context, string, uploadAt) (*manifest.Manifest, error), sm sweptManifest) sweptManifest {
		if f == nil {
			sm.err = errors.New("no reader of it")
			return sm
		}
		sm.m, sm.err = f(ctx, bucket, u)
		return sm
	}
	if key, ok := manifestIn(listing, u, manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName); ok {
		return readWith(read.final, sweptManifest{what: "manifest", key: key, sealed: true})
	}
	if key, ok := plaintextManifestIn(listing, u); ok {
		m, err := readListedManifest(ctx, client, bucket, key, u.id)
		return sweptManifest{m: m, what: "manifest", key: key, err: err}
	}
	if key, ok := manifestIn(listing, u, manifest.PartialEncryptedManifestFileNameGZ); ok {
		return readWith(read.partial, sweptManifest{what: "partial manifest", key: key, sealed: true})
	}
	if key, ok := manifestIn(listing, u, manifest.PartialManifestFileNameGZ); ok {
		return readWith(read.partial, sweptManifest{what: "partial manifest", key: key})
	}
	return sweptManifest{}
}

// manifestIn returns the key of the first of names listing holds in upload
// u's root, under each of its uploads prefixes in turn.
func manifestIn(listing map[string]listedObject, u uploadAt, names ...string) (string, bool) {
	for _, lp := range manifest.UploadsPrefixes(u.prefix) {
		for _, name := range names {
			if k := lp + u.id + "/" + name; hasKey(listing, k) {
				return k, true
			}
		}
	}
	return "", false
}

// recordsRootedPrefix reports whether m records "/p" for prefix p: one a
// release before v0.44.0 stored under a rooted root.
func recordsRootedPrefix(m *manifest.Manifest, prefix string) bool {
	return manifest.IsRootedPrefix(m.Prefix) && manifest.NormalizePrefix(m.Prefix) == prefix
}

// sweptRootedKey returns the first key m names under one of roots, in
// bucket, or "". A manifest that names one there is held by what is there,
// whatever prefix it records, as budget reconcile judges one (#2141).
func sweptRootedKey(m *manifest.Manifest, bucket string, roots []string) string {
	var keys []string
	for i := range m.Chunks {
		keys = append(keys, m.Chunks[i].S3Key)
	}
	for i := range m.Files {
		keys = append(keys, m.Files[i].S3Key)
	}
	for i := range m.Shards {
		keys = append(keys, m.Shards[i].ChunkKeys...)
	}
	for _, k := range keys {
		k = strings.TrimPrefix(k, "s3://"+bucket+"/")
		if slices.ContainsFunc(roots, func(root string) bool { return strings.HasPrefix(k, root) }) {
			return k
		}
	}
	return ""
}

// rootedSweepBase is what a listing of one of the bases refuseRootedSweep
// lists, /p/uploads/ or /p//uploads/, or the base path.Join cleans
// "/p/uploads" to, found: the upload IDs with objects there, or err.
type rootedSweepBase struct {
	ids map[string]bool
	err error
}

// listRootedSweepBase lists base in bucket for refuseRootedSweep, by upload
// ID. #2141 (c): it lists each base once, for every upload at the prefix it
// is of, rather than each root of each upload, which nearly always holds
// nothing: a sweep of a prefix with N uploads made 2N LISTs more. Only an
// upload found there has its root listed, to name its objects and to confirm
// them: S3 can answer a prefix that holds only delete markers, as the
// emulator does. A base it can't list, as under a policy whose s3:ListBucket
// has an s3:prefix condition, has each root listed alone.
func listRootedSweepBase(ctx context.Context, client reconcileClient, bucket, base string) rootedSweepBase {
	l := rootedSweepBase{ids: map[string]bool{}}
	pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(base),
		Delimiter: aws.String("/")})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return rootedSweepBase{err: fmt.Errorf("list s3://%s/%s: %w", bucket, base, err)}
		}
		for _, cp := range page.CommonPrefixes {
			l.ids[strings.TrimSuffix(strings.TrimPrefix(aws.ToString(cp.Prefix), base), "/")] = true
		}
		for _, o := range page.Contents {
			if id, _, ok := strings.Cut(strings.TrimPrefix(aws.ToString(o.Key), base), "/"); ok {
				l.ids[id] = true
			}
		}
	}
	return l
}

// rootedSweepObjects names, for refuseRootedSweep, objects, the first keys
// listed under a root it refuses for, and says when more are there.
func rootedSweepObjects(bucket string, objects []string, more bool) string {
	if len(objects) == 0 {
		return ""
	}
	named := make([]string, len(objects))
	for i, k := range objects {
		named[i] = "s3://" + bucket + "/" + k
	}
	s := " (" + strings.Join(named, ", ")
	if more {
		s += ", and more"
	}
	return s + ")"
}

// unreadRootedFiles says, for refuseRootedSweep, of an upload at prefix
// whose manifest can't tell whether it records the prefix "/p", what root,
// one of its rooted roots (rootedOrphanRoots), holds: objects, or listErr,
// the listing of it that failed. #2141 (c): and where that root is, where a
// release before v0.44.0 stored an upload to s3://b//p (rootedStoredAt), or
// a direct upload's files for s3://b//x//y, under the prefix with its // or
// . or .. collapsed (#2143).
func unreadRootedFiles(bucket, prefix, root string, listErr error) string {
	where := fmt.Sprintf("a release before v0.44.0 stored a direct upload's files for s3://%s//%s, under the prefix with its "+
		"// or . or .. collapsed (#2143)", bucket, prefix)
	for _, base := range manifest.RootedUploadsPrefixes(prefix) {
		if strings.HasPrefix(root, base) {
			where = rootedStoredAt(bucket, prefix, root)
		}
	}
	if listErr != nil {
		return fmt.Sprintf("and the listing of s3://%s/%s, where %s, failed (%v), so they may be there", bucket, root, where, listErr)
	}
	return fmt.Sprintf("and objects are under s3://%s/%s, where %s", bucket, root, where)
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
