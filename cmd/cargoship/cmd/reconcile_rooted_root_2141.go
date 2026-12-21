package cmd

// #2141, section 3: a release before v0.44.0 stored an upload to s3://b//p
// under /p/uploads/<id>/ (its sync, of s3://b//p/, under /p//uploads/<id>/,
// #2545; a direct upload's files to s3://b//x//y under /x/y/uploads/<id>/,
// where path.Join put them, #2143), and a v0.44.0–v0.51.1 resume of its
// state stored the data there and the manifest under p/uploads/<id>/. Once
// that manifest is gone, deleted by hand or by a scuttle of p, a reconcile of
// s3://b/p found nothing of the upload, and closed its entry as gone, while
// S3 bills what is under the rooted root, which errs low. No reconcile
// listing looked there. Nor did one look there for an upload whose manifest
// is stored, its data split between p/uploads/<id>/ and /p/uploads/<id>/ by
// such a resume, so the reconcile booked what is under the rooted root as
// deleted.

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// rootedCounts ends the reason an upload is held at its rooted roots.
const rootedCounts = ": reconcile counts none of its data, since a count without them would book them as deleted"

// rootedDenial is a listing of a rooted uploads prefix (reconcileRootedBases)
// that S3 denied.
type rootedDenial struct {
	base string
	err  error
}

// holdRootedRoots judges, of open, the uploads of the entries recorded open
// at prefix in bucket, each that holdCleanedRoots didn't hold, against their
// rooted roots (reconcileRootedRoots). When any of them may have data there
// (rooted), it lists each rooted uploads prefix of prefix once
// (reconcileRootedBases), with Delimiter "/", for the uploads with objects
// under it (listRootedIDs): a request per prefix and per 1,000 uploads
// there, however many entries the ledger holds (#2581 review, I3). Then it
// lists the root there of each upload it judges that the listing found, for
// its first object. It lists none when no upload may have data there: one a
// v0.52.0+ storing command recorded (rootedEntries).
//
// An upload with objects under one is held unmeasured, with a reason that
// names its roots there, and none of it counted (ListedUpload.Unmeasured), so
// its entries stay open as they are (ReconcileManifestOnly), as
// holdCleanedRoots holds one for its root under the prefix cleaned. That is
// so whatever its entries' origins, since by their ID the objects there are
// its own. For an upload the listing there (listReconcileLocationCounting)
// found no final manifest of, which of the objects there are its own can't be
// told, and a count without them would book them as deleted. For one whose
// manifest it found, the listing counts none of them: a v0.44.0–v0.51.1
// resume of a rooted state stored the chunks it made at the keys without the
// slash, and the others stayed under the rooted root, so a count of the rest
// would book them as deleted too.
//
// While S3 denies listing one, each upload that may have data there is held
// too (whyHeldDenied), but one whose stored manifest says it has none. Roots
// that are all empty leave the upload as the listing has it, gone for one
// with no manifest, so an entry held is closed by the first reconcile after
// the objects there are deleted. missing is S3 answering that the bucket
// doesn't exist; any other failure is an error.
func holdRootedRoots(ctx context.Context, c reconcileClient, bucket, prefix string, open []string, rooted func(id string) bool,
	uploads map[string]cost.ListedUpload) (missing bool, err error) {
	bases := reconcileRootedBases(prefix)
	if len(bases) == 0 || !slices.ContainsFunc(open, func(id string) bool { return judgedAtRootedRoots(id, uploads) && rooted(id) }) {
		return false, nil
	}
	found := map[string][]string{} // upload id → its rooted roots that hold objects, in bases' order
	var denied []rootedDenial
	deniedRoots := map[string][]rootedDenial{} // upload id → the listings of its rooted roots S3 denied
	for _, base := range bases {
		ids, missing, err := listRootedIDs(ctx, c, bucket, base)
		switch {
		case isAccessDenied(err):
			denied = append(denied, rootedDenial{base: base, err: err})
			continue
		case err != nil:
			return false, fmt.Errorf("list %q, where a release before v0.52.0 may have stored uploads' objects: %w",
				"s3://"+bucket+"/"+base, err)
		case missing:
			return true, nil
		}
		for _, id := range open {
			if !ids[id] || !judgedAtRootedRoots(id, uploads) {
				continue
			}
			// Then each root found is listed, for its first object: a store
			// can give a common prefix that holds no object, as an emulator
			// gives one that holds only delete markers.
			root := base + id + "/"
			out, err := s3list.ListObjectsV2(ctx, c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root),
				MaxKeys: aws.Int32(1)})
			switch {
			case isAccessDenied(err):
				deniedRoots[id] = append(deniedRoots[id], rootedDenial{base: root, err: err})
			case isNoSuchBucket(err):
				return true, nil
			case err != nil:
				return false, fmt.Errorf("list %q, where a release before v0.52.0 may have stored upload %q's objects: %w",
					"s3://"+bucket+"/"+root, id, err)
			case len(out.Contents) > 0:
				found[id] = append(found[id], root)
			}
		}
	}
	location := cost.UploadLocation(bucket, prefix)
	for _, id := range open {
		if !judgedAtRootedRoots(id, uploads) {
			continue
		}
		u := uploads[id]
		var why string
		switch {
		case len(found[id]) > 0:
			why = heldAtRootedRoots(bucket, prefix, location, u.Manifest, found[id])
		case len(denied)+len(deniedRoots[id]) > 0 && rooted(id):
			var missing bool
			if why, missing, err = whyHeldDenied(ctx, c, bucket, prefix, id, location, u.Manifest,
				slices.Concat(denied, deniedRoots[id])); err != nil || missing {
				return missing, err
			}
		}
		if why == "" {
			continue
		}
		u.Data, u.Rebalance, u.Small = nil, nil, nil // #2275: Small counts Data's classes
		u.Unmeasured = why
		uploads[id] = u
	}
	return false, nil
}

// judgedAtRootedRoots reports whether holdRootedRoots judges upload id, of
// uploads: one with an upload ID's form that no hold before it holds.
func judgedAtRootedRoots(id string, uploads map[string]cost.ListedUpload) bool {
	return uploads[id].Unmeasured == "" && manifest.IsUploadIDSegment(id)
}

// reconcileRootedBases is the rooted uploads prefixes of an entry's prefix:
// where a release before v0.44.0 stored the uploads of s3://b//p
// (/p/uploads/) and s3://b//p/ (/p//uploads/), then, when path.Join changes
// p, where it stored a direct upload's files (/x/y/uploads/ for x//y). None
// at a bucket's root.
func reconcileRootedBases(prefix string) []string {
	bases := slices.Clone(manifest.RootedUploadsPrefixes(prefix))
	if len(bases) > 0 {
		if b := path.Join("/"+manifest.NormalizePrefix(prefix), "uploads") + "/"; !slices.Contains(bases, b) {
			bases = append(bases, b)
		}
	}
	return bases
}

// reconcileRootedRoots is the rooted roots of upload id at prefix: id's root
// under each of reconcileRootedBases.
func reconcileRootedRoots(prefix, id string) []string {
	var roots []string
	for _, base := range reconcileRootedBases(prefix) {
		roots = append(roots, base+id+"/")
	}
	return roots
}

// listRootedIDs lists base in bucket, with Delimiter "/", and returns the
// upload IDs with objects under it: base<id>/ is a common prefix of a page,
// or, from a store that doesn't take the delimiter, a key's root. It fails
// on a page truncated with no token to go on, or with one it was already
// asked for, or not marked truncated with one (checkPageToken), as
// listEveryObject does: a listing cut short would miss an upload's root.
// missing is S3 answering that the bucket doesn't exist.
func listRootedIDs(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, base string) (ids map[string]bool, missing bool,
	err error) {
	where := "s3://" + bucket + "/" + base
	pages := s3list.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(base),
		Delimiter: aws.String("/")})
	ids, sent := map[string]bool{}, map[string]bool{}
	add := func(key string) {
		if id, _, ok := strings.Cut(strings.TrimPrefix(key, base), "/"); ok && id != "" {
			ids[id] = true
		}
	}
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		switch {
		case isNoSuchBucket(err):
			return nil, true, nil
		case err != nil:
			return nil, false, err
		}
		if err := checkPageToken(where, page, sent); err != nil {
			return nil, false, err
		}
		for _, p := range page.CommonPrefixes {
			add(aws.ToString(p.Prefix))
		}
		for _, o := range page.Contents {
			add(aws.ToString(o.Key))
		}
	}
	return ids, false, nil
}

// rootedLead begins the reason an upload with an entry at location is held
// at its rooted roots: listed is the listing there having found its final
// manifest.
func rootedLead(location string, listed bool) string {
	if listed {
		return fmt.Sprintf("its manifest is stored under %q, but a listing there counts none of its objects under its rooted "+
			"roots, and ", location)
	}
	return fmt.Sprintf("no manifest of it is stored under %q to name its objects, and ", location)
}

// heldAtRootedRoots is the reason an upload with an entry at location
// (prefix in bucket) is held while roots, rooted roots of it, hold objects.
func heldAtRootedRoots(bucket, prefix, location string, listed bool, roots []string) string {
	verb := "holds"
	if len(roots) > 1 {
		verb = "hold"
	}
	return fmt.Sprintf("%s%s, %s objects%s", rootedLead(location, listed), namedRootedRoots(bucket, prefix, roots), verb,
		rootedCounts)
}

// namedRootedRoots names roots, rooted roots or uploads prefixes of prefix
// in bucket, each with where it is (rootedRootStoredAt), in a sentence.
func namedRootedRoots(bucket, prefix string, roots []string) string {
	var named []string
	for _, root := range roots {
		named = append(named, fmt.Sprintf("%q, %s", "s3://"+bucket+"/"+root, rootedRootStoredAt(bucket, prefix, root)))
	}
	return joinAnd(named)
}

// whyHeldDenied is why upload id, with an entry open at location (prefix in
// bucket), is held while S3 denies the listings of denied, rooted uploads
// prefixes of prefix, or "" when it isn't. Each such prefix is named (#2581
// review, N1), with what to do, since until then the hold stays: grant the
// listings, or, for an upload with no manifest, close the entry by hand once
// nothing of it is stored there. listed is the listing at location having
// found its final manifest. For an upload whose manifest is stored, the
// manifest is read (rootedManifestAt), and holds it only when it records the
// rooted prefix or a key under a rooted root, or can't be read: an upload a
// release since v0.44.0 stored records the prefix without the slash, and the
// keys under it, unless it resumed a rooted state, so a role whose
// s3:ListBucket covers only p/* isn't left with each such upload held.
func whyHeldDenied(ctx context.Context, c reconcileClient, bucket, prefix, id, location string, listed bool,
	denied []rootedDenial) (why string, missing bool, err error) {
	var bases, quoted []string
	for _, d := range denied {
		bases, quoted = append(bases, d.base), append(quoted, strconv.Quote(d.base))
	}
	listings, succeed, prefixes := "that listing", "succeeds", "the prefix"
	if len(denied) > 1 {
		listings, succeed, prefixes = "those listings", "succeed", "the prefixes"
	}
	refused := fmt.Sprintf("S3 denied listing %s (%v), so whether objects of it are stored there can't be told",
		namedRootedRoots(bucket, prefix, bases), denied[0].err)
	allow := fmt.Sprintf("It holds the entry until %s %s: allow s3:ListBucket on bucket %q for %s %s", listings, succeed,
		bucket, prefixes, joinAnd(quoted))
	lead := rootedLead(location, listed)
	if !listed {
		// #2581 review, I4: --note is required (HandRequest.validate).
		return fmt.Sprintf("%s%s%s. %s, or, once nothing of the upload is stored there, close the entry by hand with "+
			"`cargoship budget entry close <project-id> --upload %s --location %s --class <class> --at <time> "+
			"--note \"<why>\" --apply`", lead, refused, rootedCounts, allow, shellArg(id), shellArg(location)), false, nil
	}
	records, err := rootedManifestAt(ctx, c, bucket, prefix, id)
	switch {
	case isNoSuchBucket(err):
		return "", true, nil
	case err != nil:
		records = fmt.Sprintf("whether its manifest records the prefix %q can't be told: %v", "/"+manifest.NormalizePrefix(prefix), err)
	case records == "":
		return "", false, nil // it records p: nothing of it is under a rooted root
	}
	return fmt.Sprintf("%s%s, and %s%s. %s", lead, refused, records, rootedCounts, allow), false, nil
}

// rootedManifestAt reads the final manifest of upload id stored at prefix in
// bucket, in plaintext, for whyHeldDenied, and says what in it may stand for
// objects under the upload's rooted roots (reconcileRootedRoots), or "" when
// nothing does. It reads the first it finds under each of the upload's
// roots there (manifest.UploadsPrefixes): p/uploads/<id>/, then
// p//uploads/<id>/, where a writer before #1012 stored a sync of s3://b/p/'s
// (#2581 review, I1). A manifest that records the rooted prefix ("/p" or
// "/p/", manifest.IsRootedPrefix) does: a v0.44.0–v0.51.1 resume of a state
// a release before v0.44.0 saved for s3://b//p recorded it, as the state did,
// and stored its data under /p/uploads/<id>/. So does one that records a
// chunk or file key under a rooted root, whatever prefix it records. It fails
// when none in plaintext is stored there, an encrypted one, which reconcile
// can't read, among them, or one can't be read.
//
// #2656: and one that records the prefix as typed, and no key there, stands
// for nothing there only when it is one a read trusts and names an object
// stored in its root under the prefix (unrootedUnshown): anyone who may
// PutObject under the prefix can store one that records it.
func rootedManifestAt(ctx context.Context, c reconcileClient, bucket, prefix, id string) (string, error) {
	for _, base := range manifest.UploadsPrefixes(prefix) {
		for _, name := range []string{manifest.ManifestFileNameGZ, manifest.ManifestFileName} {
			m, err := readListedManifest(ctx, c, bucket, base+id+"/"+name, id)
			switch {
			case manifest.IsNotFound(err):
				continue
			case err != nil:
				return "", err
			case manifest.IsRootedPrefix(m.Prefix):
				return fmt.Sprintf("its manifest records the prefix %q", m.Prefix), nil
			}
			if k := rootedKeyOf(m, bucket, reconcileRootedRoots(prefix, id)); k != "" {
				return fmt.Sprintf("its manifest records an object at %q, under its rooted roots", "s3://"+bucket+"/"+k), nil
			}
			return unrootedUnshown(ctx, c, bucket, prefix, base+id+"/"+name, m) // #2656
		}
	}
	return "", fmt.Errorf("no manifest of it in plaintext is stored under %q", cost.UploadLocation(bucket, prefix))
}

// rootedKeyOf returns the first chunk or file key m records, as recorded,
// or bucket-qualified (s3://bucket/key), that is under one of roots, or "".
func rootedKeyOf(m *manifest.Manifest, bucket string, roots []string) string {
	under := func(k string) bool {
		k = strings.TrimPrefix(k, "s3://"+bucket+"/")
		return slices.ContainsFunc(roots, func(root string) bool { return strings.HasPrefix(k, root) })
	}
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
		if under(k) {
			return strings.TrimPrefix(k, "s3://"+bucket+"/")
		}
	}
	return ""
}

// rootedRootStoredAt says where root, a rooted root of an upload with an
// entry at prefix in bucket (reconcileRootedRoots), or a rooted uploads
// prefix of it (reconcileRootedBases), is: where a release before v0.52.0
// stored an upload to s3://b//p or s3://b//p/ (rootedStoredAt), or a direct
// upload's files for s3://b//x//y, under the prefix with its // or . or ..
// collapsed (#2143).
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

// rootedEntries returns, for the entries recorded at location in l, whether
// reconcile lists the rooted roots of an upload with one open there
// (holdRootedRoots): unless it is known to have no data a release before
// v0.52.0 stored under them.
//
// The accrual ledger is new in v0.52.0, which stores no upload under a
// rooted root: its upload, sync and create keep the prefix normalized, and a
// resume refuses a state that records "/p" (#2132). So a record of the
// storing command (AccrualFromRecord) at the normalized location says the
// upload was stored there, and that nothing of the upload of that ID at
// that location is under a rooted root, open or closed: a lifecycle class
// change or a move closes it and opens a reconcile's entry of the same data
// (#2581 review, I2). Settlement drops it a month or more after its close,
// and nothing links the reconcile's entry to it, so its project's digest
// keeps its upload and location (cost.AccrualDigest.Recorded, #2587), which
// say the same, while an open entry of the upload is in the ledger (#2581
// review, round 2, R2-I1). Each is the proof of the upload at the location
// both name, never of the upload ID alone, which two datasets can share. A
// record settled before this build, or whose digest a release that doesn't
// know them (v0.53.0) wrote again, keeps none, and the upload is listed
// again: under a denial, with a manifest not readable in plaintext, it is
// held on every run, which errs high and names the grant. A record whose
// location keeps the rooted spelling (cost.IsRootedLocation), as the record
// of a version found stored (#1934) does for one whose manifest records
// "/p" (foundLocation), says the opposite, open or closed, and so does a
// dropped one's. v0.52.0 to v0.53.0 recorded that version at the normalized
// location, so their record of it is a proof that may be false, as #2581's
// residual 2 has it, and since #2587 it outlives settlement too, for as long
// as an entry of the upload is open. An entry `balance --execute` opened
// (AccrualRebalanced) stands for the chunks it wrote under the normalized
// prefix, but says nothing of the rest of the upload, which it can run on
// an upload held rooted, so it is no such record. Nor is any other origin:
// an entry adopted from a release before v0.52.0, a reconcile's, a change by
// hand, a project's carried totals, and one this build doesn't know. An
// open entry of one of those but a reconcile's or a rebalance's lists the
// roots even beside a record, and so does an upload none of whose entries
// are found at location, as ReconcileOpenUploads counts them.
func rootedEntries(l cost.AccrualLedger, location string) func(id string) bool {
	want := canonicalReconcileLocation(location)
	recorded, unsure := map[string]bool{}, map[string]bool{}
	for _, e := range l.Entries {
		if e.UploadID == "" || want == "" || canonicalReconcileLocation(e.Location) != want {
			continue
		}
		switch {
		case cost.IsRootedLocation(e.Location):
			unsure[e.UploadID] = true
		case e.Origin == cost.AccrualFromRecord:
			recorded[e.UploadID] = true
		}
		if _, closed := e.ClosedAt(); !closed && !slices.Contains([]cost.AccrualOrigin{cost.AccrualFromRecord,
			cost.AccrualReconciled, cost.AccrualRebalanced}, e.Origin) {
			unsure[e.UploadID] = true
		}
	}
	for _, d := range l.Digests {
		for _, r := range d.Recorded {
			if r.UploadID == "" || want == "" || canonicalReconcileLocation(r.Location) != want {
				continue
			}
			if cost.IsRootedLocation(r.Location) {
				unsure[r.UploadID] = true
			} else {
				recorded[r.UploadID] = true
			}
		}
	}
	return func(id string) bool { return !recorded[id] || unsure[id] }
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
