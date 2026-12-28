package cmd

// What `delete`, `dataset prune`, `scuttle` and `ghostship scuttle
// --purge-data` delete of an upload is recorded in the budget store as closes
// of its accrual entries (#1473), so deleted data stops accruing.
//
// The uploads recorded are those the keys it deletes are objects of
// (uploadOwners), not only those it set out to delete (#1941 review): a
// compacted manifest names objects under the roots of the versions an
// earlier prune deleted, which a later prune or delete deletes through it,
// and a scuttle deletes whatever is under its prefix, entries with no
// location among them (recorded before v0.52.0), which the budget store
// matches by upload ID. A key is one upload's object, the one whose root it
// is under (#1941 review r3). Each lists the uploads' roots just before it
// deletes, and again after:
//   - what it deleted of the upload is the data objects the listing before
//     found that S3 confirmed deleted and the listing after doesn't find (one
//     stored again since isn't deleted);
//   - what is left is what the listing after finds, never what the listing
//     before found less what was deleted: a prune running at the same time
//     may have deleted more, and a count from before would leave that open,
//     erring high (8 GiB against a true 4, #1913 review);
//   - none of its data left is a whole deletion, which closes every entry of
//     the upload under its location.
//
// Data objects are counted as `budget reconcile` counts them
// (listReconcileLocationCounting): every object under the upload's roots but its
// final manifests and control objects, and the files a direct upload before
// #2052 stored under the prefix as path.Join cleaned it, all of an upload's
// or none (cleanedFilesOf, #2110). It is recorded only when a budget
// store exists, and best-effort, as recording an upload is: the objects are
// deleted whatever it does, so a failure is a warning, and `budget
// reconcile` closes what it left open.

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"iter"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/dustin/go-humanize"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// uploadAt is upload id, stored under prefix.
type uploadAt struct {
	prefix, id string
}

// owns reports whether key is under one of u's roots, and whether it is one
// of u's data objects there, as `budget reconcile` counts them. A direct
// upload's files under the prefix cleaned are under none of them
// (cleanedFiles).
func (u uploadAt) owns(key string) (under, data bool) {
	for _, lp := range manifest.UploadsPrefixes(u.prefix) {
		if id, name, ok := manifest.UploadIDFromKey(lp, key); ok && id == u.id {
			return true, !isFinalManifestName(name) && !isUploadControlObject(name)
		}
	}
	return false, false
}

// uploadsOfKey is the uploads key may be an object of, outermost first: for
// each uploads/<id>/ in it that starts a path segment and has a name after
// it, upload <id> at the prefix before it, normalized, so that a writer's
// before #1012 (p//uploads/) is p's, as owns finds it. A prefix or an
// object's name with a segment named uploads gives more than one, of which
// the key is one's object (uploadOwners): uploads/2024/uploads/<x>/a.txt is
// x's, and so is <x>'s files/uploads/<y>/f.txt, not y's.
func uploadsOfKey(key string) []uploadAt {
	var out []uploadAt
	for _, c := range candidatesOfKey(key) {
		out = append(out, c.upload)
	}
	return out
}

// keyCandidate is an upload a key may be an object of, and the key's name
// under its root.
type keyCandidate struct {
	upload uploadAt
	name   string
}

// candidatesOfKey is uploadsOfKey, with the key's name under each.
func candidatesOfKey(key string) []keyCandidate {
	const seg = "uploads/"
	var out []keyCandidate
	for i := 0; i < len(key); {
		j := strings.Index(key[i:], seg)
		if j < 0 {
			break
		}
		at := i + j
		if at == 0 || key[at-1] == '/' {
			if id, name, ok := manifest.UploadIDFromKey(key[:at+len(seg)], key); ok {
				out = append(out, keyCandidate{upload: uploadAt{prefix: manifest.NormalizePrefix(key[:at]), id: id}, name: name})
			}
		}
		i = at + 1
	}
	return out
}

// uploadOwners says which upload a listed key is an object of: of those it
// may be (uploadsOfKey), the outermost that is an upload, one the budget
// store has an open entry of (tracked, by ID) or whose final manifest or
// control object (isUploadControlObject: a partial manifest, as an
// interrupted upload leaves, or a compaction's copy of a final manifest) a
// listing found (#1941 review r4). A key under an upload's root is that
// upload's object, whatever its name holds below it: a direct upload of a
// local mirror of a bucket stores <x>/files/uploads/<y>/f.txt, which is x's,
// and deleting it leaves y, stored elsewhere, open (#1941 review r3). The
// first candidate isn't always the upload, since a prefix may hold a
// segment named uploads (uploads/2024/), and an upload ID's shape isn't
// checked. A key with no candidate that is an upload is none's. A candidate
// with no entry and none of those objects listed is taken for a prefix, so
// the one case it errs in is an upload with no entry and no final or
// partial manifest (each deleted, or none stored yet) holding a copy of the
// root of an upload whose entry has no location (recorded before v0.52.0):
// a deletion of the copy closes that entry. A located entry isn't closed so,
// since a deletion leaves an entry recorded under another location
// (cost.DeletionElsewhere).
//
// #2110, item 1: a direct upload's file under the prefix cleaned (cleanedFiles)
// is that upload's object, not one of the upload at the cleaned prefix whose
// root it is in, unless a listing found that one's manifest or control
// object there (withCleaned).
//
// #2687: an upload stored under another's root, at <p>/uploads/<A>/nested,
// has its objects at keys whose outermost upload is A, so they were taken
// for A's: a delete of the inner upload closed A's entries with what it
// deleted, and left the inner upload's open on data that was gone. Of the
// uploads a key may be an object of, the innermost one the budget store has
// an open entry of at that very location (located, withLocated) is the
// key's. A mirror's copy of another upload's objects, as above, isn't taken
// for that upload's: its entry records where it is stored, not the mirror's
// root. An entry with no location (recorded before v0.52.0) is matched as
// before.
type uploadOwners struct {
	tracked   map[string]bool
	manifests map[uploadAt]bool
	// located is the uploads with an open entry at their location
	// (locatedOpenEntries).
	located map[uploadAt]bool
	// cleaned is the upload each file under the prefix cleaned is an object
	// of, and files those of each upload. whole is, for each key under a
	// root bound whole (cleanedFiles.whole), every upload whose root it is
	// under: it is an object of each (withCleaned).
	cleaned map[string]uploadAt
	files   map[uploadAt]map[string]bool
	whole   map[string][]uploadAt
	// rooted is the rooted roots of each upload held rooted (withRooted).
	rooted map[uploadAt]heldRooted
}

// heldRooted is what the record of a delete is given of an upload held
// rooted (listBeforeDeletionRooted, #2141 (a)): roots, its rooted roots, and
// files, the keys its manifest names its files at (ownFileKeys). A release
// before v0.44.0 stored a direct upload's files at /p/uploads/<id>/<path>,
// so a source file at the top of its tree named manifest.json is at a key a
// final manifest has. It is the upload's file, a data object, as delete
// takes it (the #2472 review, I2; the #2583 review, N2).
type heldRooted struct {
	roots []string
	files map[string]bool
}

// owns reports whether key is under one of h's roots, and whether it is a
// data object there: a file h's manifest names, or any object but a final
// manifest or a control object.
func (h heldRooted) owns(key string) (under, data bool) {
	name, ok := underRootedRoot(key, h.roots)
	if !ok {
		return false, false
	}
	return true, h.files[key] || !isFinalManifestName(name) && !isUploadControlObject(name)
}

// newUploadOwners is the uploadOwners of tracked, and of the final manifests
// and control objects listings found.
func newUploadOwners(tracked map[string]bool, listings ...map[string]listedObject) uploadOwners {
	o := uploadOwners{tracked: tracked, manifests: map[uploadAt]bool{}}
	for _, l := range listings {
		for k := range l {
			for _, c := range candidatesOfKey(k) {
				if isFinalManifestName(c.name) || isUploadControlObject(c.name) {
					o.manifests[c.upload] = true
				}
			}
		}
	}
	return o
}

// withCleaned is o, with the files of cleaned the objects of the uploads
// whose files they are, but those in a root a listing found a final
// manifest or control object of the upload at the cleaned prefix in: they
// are that upload's (#2088 review, H1), as `budget reconcile` takes them
// (addCleanedFiles), and none of the upload's files there is counted. #2799:
// but those bound whatever is named there (cleanedFiles.unheld).
//
// The #2804 review, round 3: the files of an upload bound whole
// (cleanedFiles.whole, wholeCleanedFiles) are objects of it, and of every
// other upload bound whole whose root holds them (o.whole), not of one
// upload a rule picks. A root nested in another's, W's
// x/y/uploads/V/x/uploads/W/ inside V's x/y/uploads/V/, or one two uploads
// share, V's at x//y and at x/./y, both cleaned to x/y, holds keys that may
// be either upload's, and no listing tells whose. Rounds 1 and 2 gave each
// to one, the upload whose root is innermost, where the budget store tracks
// it, and where that was wrong the other's entry closed without an object S3
// bills, which errs low; the second of two sharing a root got nothing. Each
// counts it as left now, and the close of each records its deletion short
// by it (AccrualEntry.deletedOf), which errs high, never low. The files of
// a delete or prune (cleanedFilesOf) are each upload's own, all of them, as
// #2110 counts them, all or none: no rule of roots applies to them.
func (o uploadOwners) withCleaned(cleaned map[uploadAt]cleanedFiles) uploadOwners {
	for _, u := range slices.SortedFunc(maps.Keys(cleaned), compareUploadAt) {
		c := cleaned[u]
		if o.manifests[c.at] && !c.unheld {
			continue
		}
		if o.cleaned == nil {
			o.cleaned, o.files = map[string]uploadAt{}, map[uploadAt]map[string]bool{}
		}
		o.files[u] = c.files
		for k := range c.files {
			if !c.whole {
				o.cleaned[k] = u
				continue
			}
			if o.whole == nil {
				o.whole = map[string][]uploadAt{}
			}
			o.whole[k] = append(o.whole[k], u)
		}
	}
	return o
}

// of is the upload key is an object of, and false when it is none's.
func (o uploadOwners) of(key string) (uploadAt, bool) {
	if u, ok := o.cleaned[key]; ok {
		return u, true
	}
	// The #2797 review, round 3: the innermost rooted root that holds key,
	// as locatedWithin takes the upload nested deepest, and of two as deep
	// the first upload in order. The first of the map whose root held it
	// was V's or W's by chance, for W's root inside V's.
	var in uploadAt
	depth := -1
	for u, h := range o.rooted {
		for _, r := range h.roots {
			if name, ok := strings.CutPrefix(key, r); ok && name != "" &&
				(len(r) > depth || len(r) == depth && compareUploadAt(u, in) < 0) {
				in, depth = u, len(r)
			}
		}
	}
	if depth >= 0 {
		return in, true
	}
	uploads := uploadsOfKey(key)
	if u, ok := locatedWithin(uploads, 0, o.located); ok { // #2687: an upload nested in another's root
		return u, true
	}
	for _, u := range uploads {
		if o.tracked[u.id] || o.manifests[u] {
			return u, true
		}
	}
	return uploadAt{}, false
}

// locatedWithin is, of uploads, the uploads a key may be an object of,
// outermost first (uploadsOfKey), the one nested deepest past uploads[outer]
// that located holds (locatedOpenEntries), and false when located holds
// none of them: an upload stored under another's root whose open entry
// records its location, whose objects are its own (#2687). The record of a
// deletion and the listing of a reconcile both take a key for it (#2694),
// a reconcile only once it has listed that location (runBudgetReconcile).
func locatedWithin(uploads []uploadAt, outer int, located map[uploadAt]bool) (uploadAt, bool) {
	for i := len(uploads) - 1; i > outer; i-- {
		if located[uploads[i]] {
			return uploads[i], true
		}
	}
	return uploadAt{}, false
}

// withLocated is o, with located the uploads the budget store has an open
// entry of at their location (locatedOpenEntries): the one of those a key
// may be an object of that is nested deepest is the key's (#2687).
func (o uploadOwners) withLocated(located map[uploadAt]bool) uploadOwners {
	o.located = located
	return o
}

// withRooted is o, with each object under a rooted root of an upload of
// rooted (listBeforeDeletionRooted) an object of that upload. One under
// /x/y/uploads/<id>/, the rooted root of a direct upload's files for
// s3://b//x//y, is under the uploads/ tree of x/y, so uploadsOfKey takes it
// for upload <id> at x/y, not at x//y (#2141).
func (o uploadOwners) withRooted(rooted map[uploadAt]heldRooted) uploadOwners {
	if len(rooted) > 0 {
		o.rooted = rooted
	}
	return o
}

// underRootedRoot returns key's name under the one of roots it is under,
// and false when it is under none.
func underRootedRoot(key string, roots []string) (string, bool) {
	for _, r := range roots {
		if name, ok := strings.CutPrefix(key, r); ok && name != "" {
			return name, true
		}
	}
	return "", false
}

// withUploadsOf is uploads, then every other upload keys are objects of
// (uploadsOfKey), sorted, each once, with its prefix normalized.
func withUploadsOf(uploads []uploadAt, keys []string) []uploadAt {
	seen := map[uploadAt]bool{}
	out := make([]uploadAt, 0, len(uploads))
	for _, u := range uploads {
		u.prefix = manifest.NormalizePrefix(u.prefix)
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	var more []uploadAt
	for _, k := range keys {
		for _, u := range uploadsOfKey(k) {
			if !seen[u] {
				seen[u] = true
				more = append(more, u)
			}
		}
	}
	slices.SortFunc(more, func(a, b uploadAt) int {
		return cmp.Or(strings.Compare(a.prefix, b.prefix), strings.Compare(a.id, b.id))
	})
	return append(out, more...)
}

// byUpload is objects divided by the upload each is an object of (owners),
// each in one, but one under a root bound whole, which is in each upload's
// whose root it is under (uploadOwners.whole); an object that is none's is
// left out. The #2804 review, round 5: one under a root bound whole is the
// upload's of owners.of too, when the budget store tracks it and it isn't
// bound whole there, such as W, stored at x/y/uploads/V/x inside V's root
// bound whole, x/y/uploads/V/. It went to V alone, and W's entry closed
// while its object stays billed, which errs low.
func byUpload(objects map[string]listedObject, owners uploadOwners) map[uploadAt]map[string]listedObject {
	out := map[uploadAt]map[string]listedObject{}
	add := func(u uploadAt, k string, o listedObject) {
		if out[u] == nil {
			out[u] = map[string]listedObject{}
		}
		out[u][k] = o
	}
	for k, o := range objects {
		us := owners.whole[k]
		for _, u := range us {
			add(u, k, o)
		}
		u, ok := owners.of(k)
		switch {
		case !ok:
		case len(us) == 0, owners.tracked[u.id] && !slices.Contains(us, u):
			add(u, k, o)
		}
	}
	return out
}

// balanceChunk is the chunk ID of key when it is one of u's objects named as
// `balance --execute` names the chunks it writes,
// shard-N/chunk-rebalance-M.tar[.zst] under u's root (pipeline's
// executeRebalancing): M, which the budget store divides an upload's data
// into cohorts by (#1473).
func (u uploadAt) balanceChunk(key string) (int64, bool) {
	for _, lp := range manifest.UploadsPrefixes(u.prefix) {
		if id, name, ok := manifest.UploadIDFromKey(lp, key); ok && id == u.id {
			_, m, ok := parseBalanceChunkName(name)
			return int64(m), ok
		}
	}
	return 0, false
}

// rootsOf is the roots of uploads (uploadRoots), each once.
func rootsOf(uploads []uploadAt) []string {
	var roots []string
	for _, u := range uploads {
		for _, r := range uploadRoots(u.prefix, u.id) {
			if !slices.Contains(roots, r) {
				roots = append(roots, r)
			}
		}
	}
	return roots
}

// listedObject is an object as a listing found it: the storage class S3
// lists it in (listedClassOf) and its size.
type listedObject struct {
	class string
	size  int64
}

// listedObjectOf is o as a listing found it.
func listedObjectOf(o s3types.Object) listedObject {
	return listedObject{class: listedClassOf(o), size: aws.ToInt64(o.Size)}
}

// listObjectsUnder lists every object under each of prefixes in bucket, by
// key. A bucket S3 answers doesn't exist is an error: a deletion's listing
// that can't say what is left records nothing.
func listObjectsUnder(ctx context.Context, client s3.ListObjectsV2APIClient, bucket string, prefixes []string) (map[string]listedObject, error) {
	out := map[string]listedObject{}
	for _, p := range prefixes {
		missing, err := listEveryObject(ctx, client, bucket, p, func(o s3types.Object) { out[aws.ToString(o.Key)] = listedObjectOf(o) })
		switch {
		case err != nil:
			return nil, err
		case missing:
			return nil, fmt.Errorf("list %q: S3 answers that the bucket doesn't exist", "s3://"+bucket+"/"+p)
		}
	}
	return out, nil
}

// accrualDeletionOf is what a deletion did to u's data under bucket, for
// cost.Manager.RecordDeletion. before and after are listings of (at least)
// u's roots made just before the deletion and after it, and confirmed is
// the keys S3 confirmed it deleted. ok is false when it deleted none of u's
// objects, or none of its data while some is left: there is nothing to
// record. A deletion that isn't whole gives its balance chunks (Chunks), each
// it deleted and each left in a class it deleted data in, so the budget
// store closes each against its cohort (#1473). cleaned is the keys of u's
// files under its prefix as path.Join cleaned it (uploadOwners.withCleaned),
// each a data object of u's, though under none of its roots (#2110).
func accrualDeletionOf(bucket string, u uploadAt, reason cost.CloseReason, before, after map[string]listedObject,
	confirmed, cleaned map[string]bool) (cost.AccrualDeletion, bool) {
	return accrualDeletionAt(bucket, u, heldRooted{}, reason, before, after, confirmed, cleaned)
}

// accrualDeletionAt is accrualDeletionOf for u, whose rooted roots and
// files there, for one held rooted, are rooted (listBeforeDeletionRooted):
// an object under one of them is u's too, a data object unless it is a final
// manifest or a control object, as under its own roots (#2141), or a file
// u's manifest names there (heldRooted.owns).
func accrualDeletionAt(bucket string, u uploadAt, rooted heldRooted, reason cost.CloseReason, before, after map[string]listedObject,
	confirmed, cleaned map[string]bool) (cost.AccrualDeletion, bool) {
	d := cost.AccrualDeletion{UploadID: u.id, Location: cost.UploadLocation(bucket, u.prefix), Reason: reason}
	owns := func(k string) (under, data bool) {
		if cleaned[k] {
			return true, true
		}
		if under, data := rooted.owns(k); under {
			return true, data
		}
		return u.owns(k)
	}
	deleted := false
	classes := map[string]cost.DeletedClass{}
	var chunks []cost.DeletedChunk
	for k, o := range before {
		under, data := owns(k)
		if _, stored := after[k]; !under || !confirmed[k] || stored {
			continue
		}
		deleted = true
		if data {
			c := classes[o.class]
			c.DeletedBytes += o.size
			c.DeletedObjects++
			classes[o.class] = c
			if id, ok := u.balanceChunk(k); ok {
				chunks = append(chunks, cost.DeletedChunk{ListedChunk: cost.ListedChunk{ID: id, Class: o.class, Bytes: o.size}, Deleted: true})
			}
		}
	}
	left := map[string]cost.ListedClass{}
	var kept []cost.DeletedChunk
	for k, o := range after {
		if _, data := owns(k); data {
			l := left[o.class]
			l.Bytes += o.size
			l.Objects++
			left[o.class] = l
			if id, ok := u.balanceChunk(k); ok {
				kept = append(kept, cost.DeletedChunk{ListedChunk: cost.ListedChunk{ID: id, Class: o.class, Bytes: o.size}})
			}
		}
	}
	switch {
	case !deleted:
		return d, false
	case len(left) == 0:
		d.Whole = true
		return d, true
	case len(classes) == 0:
		return d, false
	}
	for class, c := range classes {
		c.RemainingBytes, c.RemainingObjects = left[class].Bytes, left[class].Objects
		classes[class] = c
	}
	for _, c := range kept {
		if _, ok := classes[c.Class]; ok {
			chunks = append(chunks, c)
		}
	}
	slices.SortFunc(chunks, func(a, b cost.DeletedChunk) int {
		return cmp.Or(cmp.Compare(a.ID, b.ID), strings.Compare(a.Class, b.Class), cmp.Compare(a.Bytes, b.Bytes), compareBool(a.Deleted, b.Deleted))
	})
	d.Classes, d.Chunks = classes, chunks
	return d, true
}

// compareBool orders false before true.
func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case !a:
		return -1
	}
	return 1
}

// deletionRecord records in the budget store what a deletion of uploads in
// bucket does to them, from a listing of their roots made just before it.
// A nil deletionRecord records nothing.
type deletionRecord struct {
	client  s3.ListObjectsV2APIClient
	bucket  string
	reason  cost.CloseReason
	uploads []uploadAt
	// roots is what the listings list together: every root of uploads, or a
	// prefix they are all under, but those of cleaned.
	roots  []string
	before map[string]listedObject
	// cleaned is the files of uploads a direct upload before #2052 stored
	// under the prefix as path.Join cleaned it (cleanedFilesOf), whose roots
	// there are listed each on its own (listCleaned), and unlisted those of
	// them a listing failed of, before the deletion or after it: the uploads
	// whose root one is are left out of the record.
	cleaned  map[uploadAt]cleanedFiles
	unlisted map[string]bool
	// rooted is the rooted roots of each of uploads held rooted
	// (listBeforeDeletionRooted, #2141), which roots holds: what is under
	// them is the upload's (uploadOwners.withRooted, accrualDeletionAt).
	rooted map[uploadAt]heldRooted
	// omit reports a key the listings leave out, before the deletion and
	// after it (omitting); nil leaves none out.
	omit func(key string) bool
}

// omitting has r leave out of its listings, before the deletion and after
// it, each key omit reports, and returns r: an object of another upload's
// stored inside the root of one a delete or a prune removes, which it keeps
// (#2877, #2935). Listed with the upload's root, such an object was what
// the deletion left of that upload, the outermost a key may be an object of
// that the budget store tracks, unless the inner upload's own entry records
// its location (#2687): the upload's entry stayed open on the inner upload's
// bytes, and they were billed twice when that upload was tracked elsewhere
// (the #2943 review, round 1, finding 4). A nil r is nil.
func (r *deletionRecord) omitting(omit func(key string) bool) *deletionRecord {
	if r == nil || omit == nil {
		return r
	}
	r.omit = omit
	maps.DeleteFunc(r.before, func(k string, _ listedObject) bool { return omit(k) })
	return r
}

// listBeforeDeletion lists the roots of uploads in bucket, and of every other
// upload keys are objects of (withUploadsOf), just before keys are deleted,
// for a deletionRecord. It returns nil, recording nothing, when there is no
// budget store or nothing to record; and, with a warning on errW, when the
// listing fails.
//
// #2110, item 1: and the root of each upload's files in cleaned, those a
// direct upload before #2052 stored under the prefix as path.Join cleaned
// it, which delete and dataset prune delete there (#2088), so that what is
// deleted of them and what is left is counted, as `budget reconcile` counts
// them (#2106). Counted under the upload's roots alone, a delete S3 refused
// one file of found nothing deleted, and the upload accrued on what was; a
// prune S3 refused one of, which deleted the manifest, found nothing left,
// and closed the upload's entry whole, which errs low. A root is listed even
// when none of its files is deleted: a prune keeps those another manifest
// there names (keysNotNamedBy).
//
// #2131 review, gap 3: each such root is listed on its own (listCleaned).
// Listed with the others, a role S3 refuses a listing of one, which main
// never listed, lost the record of every upload the deletion deleted of.
func listBeforeDeletion(ctx context.Context, errW io.Writer, client s3.ListObjectsV2APIClient, bucket string, reason cost.CloseReason,
	uploads []uploadAt, keys []string, cleaned map[uploadAt]cleanedFiles) *deletionRecord {
	return listBeforeDeletionRooted(ctx, errW, client, bucket, reason, uploads, keys, cleaned, nil)
}

// listBeforeDeletionRooted is listBeforeDeletion, with the rooted roots of
// each upload of uploads held rooted (manifest.RootedUploadRoots), by upload:
// /p/uploads/<id>/, where a release before v0.44.0 stored an upload to
// s3://b//p, and a v0.44.0–v0.51.1 resume of its state stored the data, then,
// when path.Join changes p, /x/y/uploads/<id>/, where such a release stored a
// direct upload's files (#2143). delete deletes the upload's objects there
// (#2141), and the record lists those roots with the others, before the
// deletion and after it, and counts what is under them as the upload's
// (deletionRecord.rooted). #2141 (a): it listed only the upload's roots under
// p, so it counted none of them. A delete S3 refused a chunk of there, which
// keeps the manifest, found nothing deleted and recorded nothing, which errs
// high; one that kept a chunk there another version names found nothing
// left once the manifest was deleted, and closed the entry whole while S3
// bills the chunk, which errs low. The #2583 review, I1: and one of an upload
// in that release's own layout, its manifest under /p/uploads/<id>/ too (or
// under /x//y/uploads/<id>/, its files under /x/y/uploads/<id>/), found
// nothing of it under p before the deletion, and recorded nothing even of a
// delete of all of it, with no word, which errs high. delete lists those
// roots itself before it deletes anything (planRootedDelete), and refuses
// when it can't, so their listing here fails only as any listing of the
// record may. nil is none.
func listBeforeDeletionRooted(ctx context.Context, errW io.Writer, client s3.ListObjectsV2APIClient, bucket string,
	reason cost.CloseReason, uploads []uploadAt, keys []string, cleaned map[uploadAt]cleanedFiles,
	rooted map[uploadAt]heldRooted) *deletionRecord {
	if len(uploads) == 0 || !budgetStoreExists() {
		return nil
	}
	uploads = withUploadsOf(uploads, keys)
	rooted = normalizedRooted(rooted)
	own := cleanedRoots(cleaned)
	roots := slices.DeleteFunc(rootsOf(uploads), func(r string) bool { return slices.Contains(own, r) })
	for _, u := range uploads {
		for _, r := range rooted[u].roots {
			if !slices.Contains(roots, r) && !slices.Contains(own, r) {
				roots = append(roots, r)
			}
		}
	}
	before, err := listObjectsUnder(ctx, client, bucket, roots)
	if err != nil {
		warnUnrecordedDeletion(errW, err)
		return nil
	}
	r := &deletionRecord{client: client, bucket: bucket, reason: reason, uploads: uploads, roots: roots, before: before, cleaned: cleaned,
		rooted: rooted}
	r.listCleaned(ctx, errW, r.before)
	return r
}

// normalizedRooted is rooted with each upload's prefix normalized, as
// withUploadsOf normalizes the uploads it is keyed by.
func normalizedRooted(rooted map[uploadAt]heldRooted) map[uploadAt]heldRooted {
	if len(rooted) == 0 {
		return nil
	}
	out := make(map[uploadAt]heldRooted, len(rooted))
	for u, h := range rooted {
		u.prefix = manifest.NormalizePrefix(u.prefix)
		n := out[u]
		n.roots = append(n.roots, h.roots...)
		for k := range h.files {
			if n.files == nil {
				n.files = map[string]bool{}
			}
			n.files[k] = true
		}
		out[u] = n
	}
	return out
}

// cleanedRoots is the roots of cleaned's files, sorted, each once.
func cleanedRoots(cleaned map[uploadAt]cleanedFiles) []string {
	var roots []string
	for _, c := range cleaned {
		if !slices.Contains(roots, c.root) {
			roots = append(roots, c.root)
		}
	}
	slices.Sort(roots)
	return roots
}

// listCleaned lists each root of r.cleaned on its own into objects, but those
// a listing failed of already. One whose listing fails is unlisted, and each
// upload whose files are in it is left out of the record, as `budget
// reconcile` leaves one it can't list there unmeasured (addCleanedFiles),
// said on errW: what is left of it there can't be told.
func (r *deletionRecord) listCleaned(ctx context.Context, errW io.Writer, objects map[string]listedObject) {
	for _, root := range cleanedRoots(r.cleaned) {
		if r.unlisted[root] {
			continue
		}
		got, err := listObjectsUnder(ctx, r.client, r.bucket, []string{root})
		if err != nil {
			if r.unlisted == nil {
				r.unlisted = map[string]bool{}
			}
			r.unlisted[root] = true
			for _, u := range slices.SortedFunc(maps.Keys(r.cleaned), compareUploadAt) {
				if r.cleaned[u].root == root {
					// #2147 review, R1: what is left of the upload there
					// is named by its manifest alone, which the deletion
					// removes. #2136: reconcile holds the entries while
					// that root holds objects, or S3 denies listing it
					// (holdCleanedRoots). #2782 review, round 3: a root
					// bound whole may hold another upload's objects.
					remove := "remove it"
					if r.cleaned[u].whole && r.bindsWhole() {
						remove = "it may be another upload's"
					}
					_, _ = fmt.Fprintf(errW, "⚠️  The budget store doesn't record this deletion of upload %q: listing its root under the prefix cleaned, "+
						"where a direct upload before v0.52.0 stored its files, failed: %v. Its entries stay open. What is left of it there, "+
						"which no manifest names once the upload's is deleted, stays billed: %s. `cargoship budget reconcile --apply` "+
						"keeps the entries open while that root holds objects, or S3 denies listing it, and closes them once nothing of the "+
						"upload is stored there or under its location.\n", u.id, err, remove)
				}
			}
			continue
		}
		maps.Copy(objects, got)
	}
}

// bindsWhole reports whether r is the record of a delete or a prune, which
// binds an upload's root under the prefix cleaned whole where it may have
// stored there (cleanedLeft.bound, #2782, #2783) and lists it before the
// deletion, not a sweep's, which binds the roots it keeps there whole and
// lists them after it alone (listBeforeSweep).
func (r *deletionRecord) bindsWhole() bool {
	return r.reason == cost.CloseDelete || r.reason == cost.ClosePrune
}

// leftOut reports whether u is left out of r's record: its root under the
// prefix cleaned couldn't be listed, or one of its own roots is one that
// couldn't (an upload stored at the cleaned prefix), or one of its rooted
// roots of r.rooted (#2755).
func (r *deletionRecord) leftOut(u uploadAt) bool {
	if c, ok := r.cleaned[u]; ok && r.unlisted[c.root] {
		return true
	}
	unlisted := func(root string) bool { return r.unlisted[root] }
	return slices.ContainsFunc(uploadRoots(u.prefix, u.id), unlisted) || slices.ContainsFunc(r.rooted[u].roots, unlisted)
}

// compareUploadAt orders uploads by prefix, then ID.
func compareUploadAt(a, b uploadAt) int {
	return cmp.Or(strings.Compare(a.prefix, b.prefix), strings.Compare(a.id, b.id))
}

// cleanedFiles is the files of an upload that a direct upload before #2052
// stored under its prefix as path.Join cleaned it, outside its roots (#2095):
// x/y/uploads/<id>/files/… for x//y. root is the upload's root there, and
// files their keys. at is the upload at the cleaned prefix whose root that
// is too, x/y's <id>: the files are another upload's, that one's, when a
// listing finds its manifest there (#2088 review, H1).
//
// #2163: swept is the upload's files/ root there (manifest.CleanedFilesRoot)
// for a delete's or prune's record, which counts with files what the
// deletion leaves there that a resume's sweep keeps and books
// (deletionRecord.sweptKept).
//
// files holds too the copies a resume kept of the upload's files, which
// its manifest doesn't record (withCleanedCopies). #2165, also noted: the
// record counted one left only in no upload root that holds a manifest, and
// took one in such a root for that upload's. #2821: the resume books it
// wherever it is, as no name tells whose it is, so the record counts it
// wherever it is too (sweptKept).
//
// unheld is whether files count as the upload's whatever manifest root
// holds, which the record then takes for none of at's
// (uploadOwners.withCleaned): a scuttle binds so every object the root
// holds (bindKeptCleaned, #2799), as an object's name is no proof of whose
// it is. whole is whether files are every object the record's listing after
// the deletion finds under root (wholeCleanedFiles), which the binding has
// none of: the #2804 review, round 1, finding 1, a scuttle's binding of the
// keys it listed before it asks to confirm took an object stored there
// after it for none of the upload's, and closed the entry without it while
// it stays billed.
//
// A delete binds its upload's root there both ways (wholeCleanedRoot,
// #2688) where the upload may have stored there (cleanedLeft.bound, the
// #2782 review, round 4), as no manifest there, read by name or read and
// judged, is proof of whose they are (round 2), and what the manifest it
// read records there is no bound on what is there (round 3). Its record's
// listing before the deletion holds that root too (listCleaned), so files
// are each key under root either listing found, one the delete takes there
// among them, with swept "".
type cleanedFiles struct {
	root   string
	at     uploadAt
	files  map[string]bool
	swept  string
	unheld bool
	whole  bool
}

// cleanedFilesOf is, by upload, the files each of ms, the manifests of
// uploads read from prefix, records under prefix as path.Join cleaned it,
// counted as `budget reconcile` counts them (cleanedFileKeys, #2106): all of
// an upload's files there or none. An upload whose manifest records a key it
// can't count as its own, one shaped like a chunk's or a manifest's in that
// root, or one in neither of its roots, has none: a deletion's listing that
// left one out would leave it out of what is left, which errs low. So has
// one with no file there.
func cleanedFilesOf(prefix string, ms ...*manifest.Manifest) map[uploadAt]cleanedFiles {
	cleaned := manifest.CleanedPrefix(prefix)
	if cleaned == "" {
		return nil
	}
	out := map[uploadAt]cleanedFiles{}
	for _, m := range ms {
		if m == nil || !manifest.IsUploadIDSegment(m.UploadID) {
			continue
		}
		root := manifest.UploadKey(cleaned, m.UploadID, "")
		if files, bad := cleanedFileKeys(m, prefix, m.UploadID, root); bad == "" && len(files) > 0 {
			out[uploadAt{prefix: manifest.NormalizePrefix(prefix), id: m.UploadID}] = cleanedFiles{
				root: root, at: uploadAt{prefix: manifest.NormalizePrefix(cleaned), id: m.UploadID}, files: files,
				swept: manifest.CleanedFilesRoot(prefix, m.UploadID)}
		}
	}
	return out
}

// listBeforeSweep is listBeforeDeletion for a deletion of every object under
// prefix in bucket (a scuttle, a purge). Its uploads are those the objects
// under prefix are objects of (uploadsOfKey), and before is the deletion's
// own listing of prefix, or nil to list it here.
//
// #2135: swept is what the sweep leaves of its uploads under the prefix as
// path.Join cleaned it (bindKeptCleaned), whose roots there are listed each
// on its own after the deletion (listCleaned), so that it is counted left.
// Those roots aren't under prefix, so the sweep deletes nothing in
// them, and a listing before it would add nothing. Counted under prefix
// alone, a scuttle of x//y found nothing left of a direct upload before
// #2052, whose files are under x/y, and closed its entry whole, though they
// are stored, which errs low.
func listBeforeSweep(ctx context.Context, errW io.Writer, client s3.ListObjectsV2APIClient, bucket, prefix string,
	reason cost.CloseReason, before map[string]listedObject, swept sweptCleaned) *deletionRecord {
	if !budgetStoreExists() {
		return nil
	}
	if before == nil {
		var err error
		if before, err = listObjectsUnder(ctx, client, bucket, []string{prefix}); err != nil {
			warnUnrecordedDeletion(errW, err)
			return nil
		}
	}
	uploads := withUploadsOf(nil, slices.Collect(maps.Keys(before)))
	if len(uploads) == 0 {
		return nil
	}
	// #2755: and the rooted roots it leaves that another upload's manifest
	// there names the objects of, what is there the upload's, so its entries
	// stay open on it. The sweep deletes nothing there, so a listing before
	// it would add nothing; after it, each is listed on its own (listOutside).
	return &deletionRecord{client: client, bucket: bucket, reason: reason, uploads: uploads, roots: []string{prefix}, before: before,
		cleaned: swept.cleaned, rooted: normalizedRooted(swept.rooted)}
}

// wholeCleanedFiles is cleaned, with the files of each upload bound whole
// (cleanedFiles.whole) every key of keys, those of the record's listings,
// under its root, so that each reader of the files sees them. A sweep's
// listing before the deletion holds none there, as the roots it binds
// aren't under its prefix (listBeforeSweep); a delete's holds what it
// lists there (listCleaned), so a key it takes there is the upload's (the
// #2782 review, round 3). The #2804 review, round 3: a key under two such roots, one
// nested in the other's or one both share, is a file of both uploads
// (uploadOwners.withCleaned). Round 2, finding 2: each key is looked at
// once, its roots found by its own prefixes that end in "/", where each
// upload bound whole scanned every key, O(uploads × keys).
func wholeCleanedFiles(cleaned map[uploadAt]cleanedFiles, keys iter.Seq[string]) map[uploadAt]cleanedFiles {
	at := map[string][]uploadAt{} // the uploads bound whole at each root
	out := cleaned
	for u, c := range cleaned {
		if !c.whole {
			continue
		}
		if len(at) == 0 {
			out = maps.Clone(cleaned)
		}
		c.files = map[string]bool{}
		out[u] = c
		at[c.root] = append(at[c.root], u)
	}
	if len(at) == 0 {
		return cleaned
	}
	for k := range keys {
		for i := range len(k) {
			if k[i] != '/' {
				continue
			}
			for _, u := range at[k[:i+1]] {
				out[u].files[k] = true
			}
		}
	}
	return out
}

// keysOfListings is the keys of each of ls, in turn.
func keysOfListings(ls ...map[string]listedObject) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, l := range ls {
			for k := range l {
				if !yield(k) {
					return
				}
			}
		}
	}
}

// warnUnrecordedDeletion says on errW that a deletion isn't recorded in the
// budget store, and why.
func warnUnrecordedDeletion(errW io.Writer, err error) {
	_, _ = fmt.Fprintf(errW, "⚠️  The budget store doesn't record this deletion: %v. What it deletes accrues there until "+
		"`cargoship budget reconcile --apply` finds it gone.\n", err)
}

// record lists r's roots again, now that the deletion is done, and records
// what S3 confirmed deleted of each upload the budget store has an open
// entry of (confirmed, its keys), saying on w what it closed and on errW what
// it couldn't record.
func (r *deletionRecord) record(ctx context.Context, w, errW io.Writer, confirmed []string) {
	if r == nil || len(confirmed) == 0 {
		return
	}
	after, err := listObjectsUnder(ctx, r.client, r.bucket, r.roots)
	if err != nil {
		warnUnrecordedDeletion(errW, fmt.Errorf("listing what is left after it: %w", err))
		return
	}
	r.listCleaned(ctx, errW, after)
	mgr, err := loadCostManager(ctx)
	if err != nil {
		warnUnrecordedDeletion(errW, err)
		return
	}
	done := make(map[string]bool, len(confirmed))
	for _, k := range confirmed {
		done[k] = true
	}
	tracked := uploadsWithOpenEntries(mgr.AccrualLedger())
	r.listOutside(ctx, errW, after, tracked) // #2216
	if r.omit != nil {
		maps.DeleteFunc(after, func(k string, _ listedObject) bool { return r.omit(k) })
	}
	// The #2804 review, round 3; #2782. Round 5, 3: a delete's listing
	// before the deletion counts too, as it lists the root it binds whole
	// (listCleaned), and so does a prune's (#2783). A sweep's is its
	// prefix's, and the roots it binds whole are outside it
	// (cleanedRootsKept), so its record counts what its listing after finds
	// there, as before #2782.
	listed := keysOfListings(after)
	if r.bindsWhole() {
		listed = keysOfListings(r.before, after)
	}
	r.cleaned = wholeCleanedFiles(r.cleaned, listed)
	owners := newUploadOwners(tracked, r.before, after).withLocated(locatedOpenEntries(mgr.AccrualLedger(), r.bucket))
	kept := r.sweptKept(ctx, after, owners, tracked) // #2163
	owners = owners.withCleaned(kept.cleaned).withRooted(r.rooted)
	before, left := byUpload(r.before, owners), byUpload(after, owners)
	var ds []cost.AccrualDeletion
	for _, u := range r.uploads {
		if !tracked[u.id] || r.leftOut(u) {
			continue
		}
		if why, ok := kept.unchecked[u]; ok {
			// #2163: as `budget reconcile` holds an upload whose root there
			// it can't check (sweptKept in budget_reconcile.go).
			_, _ = fmt.Fprintf(errW, "⚠️  The budget store doesn't record this deletion of upload %q: %s. Its entries stay open as they are. "+
				"What it left there, which no manifest names once the upload's is deleted, stays billed: remove it once you know it is no "+
				"other upload's. `cargoship budget reconcile --apply` keeps the entries open while that root holds objects, or S3 denies "+
				"listing it, and closes them once nothing of the upload is stored there or under its location.\n", u.id, why)
			continue
		}
		if d, ok := accrualDeletionAt(r.bucket, u, r.rooted[u], r.reason, before[u], left[u], done, owners.files[u]); ok {
			ds = append(ds, d)
			kept.name(errW, r.bucket, u, after)
		}
	}
	recordDeletionsWith(ctx, mgr, w, errW, ds)
}

// listOutside lists into after, each on its own, the roots of r's uploads the
// budget store has an open entry of (tracked) that no listing of r's covers:
// none of r.roots, nor a root of r.cleaned, is that root or holds it. A
// sweep lists only its prefix (listBeforeSweep), so a scuttle of a prefix
// inside an upload's root, uploads/<id>/files/sub/, found nothing of the
// upload left, and closed its entry whole while the rest of its root is
// stored, which errs low (#2216). Listed, what is left there keeps the entry
// open on it, as a delete's or prune's listing of the upload's roots does.
// One whose listing fails is unlisted, and each upload whose root it is is
// left out of the record, its entries open as they are (leftOut), said on
// errW: what is left of it can't be told.
//
// #2755: and so each rooted root of r.rooted none of those covers, as a
// sweep's record has of the rooted roots it leaves (listBeforeSweep); a
// delete's record lists its rooted roots with the others. The #2797 review,
// round 2: listed with the prefix, in one listing, one S3 refused after the
// deletion lost the record of every upload the sweep deleted, whose entries
// then accrued on deleted data, where v0.54.0 recorded them.
func (r *deletionRecord) listOutside(ctx context.Context, errW io.Writer, after map[string]listedObject, tracked map[string]bool) {
	listed := slices.Concat(r.roots, cleanedRoots(r.cleaned))
	covered := func(root string) bool {
		return slices.ContainsFunc(listed, func(p string) bool { return strings.HasPrefix(root, p) })
	}
	for _, u := range r.uploads {
		if !tracked[u.id] {
			continue
		}
		for _, root := range slices.Concat(uploadRoots(u.prefix, u.id), r.rooted[u].roots) {
			if covered(root) || r.unlisted[root] {
				continue
			}
			got, err := listObjectsUnder(ctx, r.client, r.bucket, []string{root})
			if err != nil {
				if r.unlisted == nil {
					r.unlisted = map[string]bool{}
				}
				r.unlisted[root] = true
				_, _ = fmt.Fprintf(errW, "⚠️  The budget store doesn't record this deletion of upload %q: listing what is left of it "+
					"under s3://%s/%s, outside what was deleted, failed: %v. Its entries stay open as they are, and accrue on what was "+
					"deleted until `cargoship budget reconcile --apply` finds it gone.\n", u.id, r.bucket, root, err)
				continue
			}
			maps.Copy(after, got)
			listed = append(listed, root)
		}
	}
}

// leftKept is what a delete's or prune's record counts of what the deletion
// left in each upload's files/ root under the prefix cleaned
// (cleanedFiles.swept), by the rule a resume's sweep of that root keeps and
// books objects by, manifest.CleanedLeftoverOf (#2163). cleaned is the
// record's cleaned, with kept counted as each upload's files; kept is, by
// upload, what it counts so, sorted; and unchecked is why each upload is left
// out of the record, whose root there it can't check. others is, for each
// upload of kept, what else its root there (cleanedFiles.root) holds that the
// record doesn't count as its own, sorted: `budget reconcile` keeps the
// entry open while that root holds anything (holdCleanedRoots), so removing
// kept alone may not let it close (#2163 review, N1).
type leftKept struct {
	cleaned   map[uploadAt]cleanedFiles
	kept      map[uploadAt][]string
	others    map[uploadAt][]string
	unchecked map[uploadAt]string
}

// sweptKept counts, for each upload of r.cleaned with a swept root, those
// after holds there, other than the files and copies it counts already,
// that the sweep keeps and books by its rule (#2163): each in an upload root
// below the upload's own that holds no manifest (keptNested), which may be
// the file of an upload stored inside files/ whose manifest is under another
// spelling of its prefix, so the deletion keeps it, as it keeps a nested
// copy (#2125 review B1′); and each in no such root that is neither a file
// the manifest records nor a copy of one, which a resume may have kept and
// booked, or not, as `budget reconcile` can't tell either. Counted without
// them, the deletion found nothing of the upload left, and closed its entry
// whole while they stay billed, which errs low. #2163 review, N2: one no
// resume booked is counted as left all the same, so the close records the
// deletion short by its size, deleted being what is open less what is left
// (AccrualEntry.deletedOf), and none of it when it is at least as large as
// the entry; the reconcile that closes the entry once it is gone books the
// rest, which errs high meanwhile. #2821: so is each in an upload root that
// holds an object named like a manifest, the object so named too, which the
// sweep keeps and, as no name tells whose it is, books (keptHeld); left out
// as that upload's, by the name, the record closed the entry on what the
// resume booked while it stays billed, which errs low. One with a ".", ".."
// or empty segment, or outside files/, is none the sweep looks at, and isn't
// counted. When the
// check of a root fails, denied or not, whether what is there is the
// upload's can't be told, so the upload is left out of the record, its
// entries open as they are, as reconcile holds it. An upload the budget
// store has no open entry of, or whose root there holds a manifest of the
// upload at the cleaned prefix (uploadOwners.withCleaned), isn't checked.
//
// #2165: a scuttle's record binds the upload's files/ root there too
// (bindKeptCleaned). Also noted there: each copy of the upload's files it
// counts (withCleanedCopies) was checked by the same rule, and dropped in
// a root that holds a manifest, as that upload's, which the resume didn't
// book. #2821: the resume books it now (keptHeld), and `budget reconcile`
// holds the upload as booked while such a root holds one (#2806), so a copy
// is counted wherever it is, which errs high where it is another upload's.
func (r *deletionRecord) sweptKept(ctx context.Context, after map[string]listedObject, owners uploadOwners,
	tracked map[string]bool) leftKept {
	s := leftKept{cleaned: r.cleaned}
	var keys []string
	stored := manifest.NewStoredUploads(r.client, r.bucket)
	cloned := false
	for _, u := range slices.SortedFunc(maps.Keys(r.cleaned), compareUploadAt) {
		c := r.cleaned[u]
		if c.swept == "" || !tracked[u.id] || r.leftOut(u) || owners.manifests[c.at] {
			continue
		}
		if keys == nil {
			keys = slices.Sorted(maps.Keys(after))
		}
		var kept []string
		why := ""
		for _, k := range keys {
			// A copy is counted wherever it is (#2821), so only what the
			// record doesn't count yet is checked.
			if c.files[k] || !manifest.IsCleanedLeftover(c.swept, k) {
				continue
			}
			fate, err := manifest.CleanedLeftoverOf(ctx, stored, c.swept, k)
			switch {
			case err != nil:
				why = uncheckedLeftover(r.bucket, k, err)
			case fate == manifest.LeftoverNested || fate == manifest.LeftoverFree || fate == manifest.LeftoverHeld:
				kept = append(kept, k)
			}
			if why != "" {
				break
			}
		}
		switch {
		case why != "":
			if s.unchecked == nil {
				s.unchecked = map[uploadAt]string{}
			}
			s.unchecked[u] = why
		case len(kept) > 0:
			if !cloned {
				s.cleaned, cloned = maps.Clone(r.cleaned), true
			}
			files := maps.Clone(c.files)
			for _, k := range kept {
				files[k] = true
			}
			c.files = files
			s.cleaned[u] = c
			if s.kept == nil {
				s.kept, s.others = map[uploadAt][]string{}, map[uploadAt][]string{}
			}
			s.kept[u] = kept
			for _, k := range keys {
				if strings.HasPrefix(k, c.root) && !files[k] {
					s.others[u] = append(s.others[u], k)
				}
			}
		}
	}
	return s
}

// uncheckedLeftover says why the record can't tell whether key, in bucket,
// which a deletion left in its upload's files/ root under the prefix
// cleaned, is another upload's: err, the check of its roots for a manifest,
// failed.
func uncheckedLeftover(bucket, key string, err error) string {
	where := "s3://" + bucket + "/" + key
	if isAccessDenied(err) {
		return fmt.Sprintf("S3 denied a listing it needs to tell whether %q, which the deletion left in its root under the "+
			"prefix cleaned, is another upload's (%v)", where, err)
	}
	return fmt.Sprintf("checking whether %q, which the deletion left in its root under the prefix cleaned, is another "+
		"upload's failed: %v", where, err)
}

// name says on errW what s keeps upload u's entry open on, in bucket, of
// after (#2163), and how to have it closed. Once the deletion removes the
// upload's manifest, nothing names those objects. #2163 review, N1:
// `budget reconcile --apply` closes the entry once the upload's root there
// holds nothing (holdCleanedRoots), not once they alone are gone, so it says
// so, and names what else is there (others), which the record doesn't
// count. One may be another upload's, whose manifest is in that root: while
// it is, the entry stays open, which errs high.
func (s leftKept) name(errW io.Writer, bucket string, u uploadAt, after map[string]listedObject) {
	keys := s.kept[u]
	if len(keys) == 0 {
		return
	}
	var size int64
	for _, k := range keys {
		size += after[k].size
	}
	list := func(keys []string) {
		for i, k := range keys {
			if i == maxNamedCopies {
				_, _ = fmt.Fprintf(errW, "     ... and %d more\n", len(keys)-i)
				break
			}
			_, _ = fmt.Fprintf(errW, "     - s3://%s/%s\n", bucket, k)
		}
	}
	c := s.cleaned[u]
	_, _ = fmt.Fprintf(errW, "⚠️  Budget store: upload %q's entry stays open on %s (%s) that the deletion left in s3://%s/%s. "+
		"A resume of the upload may have kept and booked them, and no manifest names them once the upload's is deleted. "+
		"One in an upload root below the upload's own may be the file of an upload stored at a prefix inside files/, "+
		"with its manifest under another spelling of that prefix. Once you know they are no other upload's or tool's, "+
		"remove them, for example with aws s3 rm (on a versioned bucket, each of their versions):\n", u.id,
		counted(len(keys), "object", "objects"), humanize.Bytes(uint64(size)), bucket, c.swept)
	list(keys)
	_, _ = fmt.Fprintf(errW, "   `cargoship budget reconcile --apply` keeps the entry open while s3://%s/%s holds any object, and "+
		"closes it once nothing is left there.\n", bucket, c.root)
	if others := s.others[u]; len(others) > 0 {
		_, _ = fmt.Fprintf(errW, "   That root also holds %s that the record doesn't count as this upload's, so the entry stays open "+
			"until they are gone too. While another upload's manifest is in that root, it stays open, which errs high:\n",
			counted(len(others), "object", "objects"))
		list(others)
	}
}

// uploadsWithOpenEntries is the IDs of the uploads l has an open entry of,
// wherever it is recorded: those a deletion may close. A carried entry
// stands for no upload (cost.AccrualEntry.StandsForUpload).
func uploadsWithOpenEntries(l cost.AccrualLedger) map[string]bool {
	out := map[string]bool{}
	for _, e := range l.Entries {
		if e.StandsForUpload() {
			out[e.UploadID] = true
		}
	}
	return out
}

// locatedOpenEntries is the uploads l has an open entry of at a location in
// bucket, as uploadsWithOpenEntries counts them: each at the prefix its
// entry's location names, normalized as uploadsOfKey normalizes one. An
// entry with no location, or one that can't be parsed, is left out (#2687).
// It takes the rule reconcile's does (cost.Manager.ReconcileOpenUploads, the
// #2718 review, round 4): cost.AccrualEntry.StandsForUpload.
func locatedOpenEntries(l cost.AccrualLedger, bucket string) map[uploadAt]bool {
	out := map[uploadAt]bool{}
	for _, e := range l.Entries {
		if !e.StandsForUpload() || e.Location == "" {
			continue
		}
		b, prefix, err := cost.ParseLocation(e.Location)
		if err != nil || b != bucket {
			continue
		}
		out[uploadAt{prefix: manifest.NormalizePrefix(prefix), id: e.UploadID}] = true
	}
	return out
}

// recordDeletionsWith records ds in mgr's budget store and says on w what
// they closed, and on errW which entries they left open that a reconcile must
// judge, and which budgets their early deletion took over.
func recordDeletionsWith(ctx context.Context, mgr *cost.Manager, w, errW io.Writer, ds []cost.AccrualDeletion) {
	reps := recordEach(ctx, mgr, errW, ds)
	printDeletions(w, errW, reps, "what was deleted", "the deleted uploads")
	printOverruns(errW, mgr.BudgetOverruns(earlyDeletionBookings(reps)), "the early deletion it booked")
}

// recordEach records each of ds in mgr's budget store, warning on errW of
// each it couldn't, and returns what those it could did.
func recordEach(ctx context.Context, mgr *cost.Manager, errW io.Writer, ds []cost.AccrualDeletion) []cost.DeletionReport {
	var reps []cost.DeletionReport
	for _, d := range ds {
		rep, err := mgr.RecordDeletion(ctx, d)
		if err != nil {
			warnUnrecordedDeletion(errW, err)
			continue
		}
		reps = append(reps, rep)
	}
	return reps
}

// printDeletions says on w what reps closed, of what (what was deleted),
// and on errW which entries of whose (the deleted uploads) they left open
// that a reconcile must judge.
func printDeletions(w, errW io.Writer, reps []cost.DeletionReport, what, whose string) {
	var closed int
	var early pricelist.Amount
	left := map[cost.DeletionCode]int{}
	for _, rep := range reps {
		closed += len(rep.Closed)
		for _, c := range rep.Closed {
			early = early.Plus(c.EarlyDeletion)
		}
		for _, s := range rep.Skipped {
			switch s.Code {
			case cost.DeletionElsewhere, cost.DeletionMeasured: // another copy's, or already as the deletion left it
			default:
				left[s.Code]++
			}
		}
	}
	if closed > 0 {
		msg := fmt.Sprintf("💰 Budget store: closed %d accrual %s of %s", closed, plural(closed, "entry", "entries"), what)
		if early.NetCost > 0 || early.ListCost > 0 {
			msg += fmt.Sprintf(", booking %s of early deletion (the rest of its storage class's minimum duration)", money(early))
		}
		_, _ = fmt.Fprintln(w, msg+".")
	}
	if n := sumValues(left); n > 0 {
		codes := make([]string, 0, len(left))
		for _, c := range slices.Sorted(maps.Keys(left)) {
			codes = append(codes, string(c))
		}
		_, _ = fmt.Fprintf(errW, "⚠️  Budget store: %d accrual %s of %s %s left open, since which one stands for "+
			"what was deleted can't be told (%s). They accrue until `cargoship budget reconcile --apply` finds the data gone.\n",
			n, plural(n, "entry", "entries"), whose, plural(n, "is", "are"), strings.Join(codes, ", "))
	}
}

// earlyDeletionBookings is the early deletion reps booked, by project
// (cost.DeletionReport.EarlyDeletionBookings), which a budget's window holds
// or doesn't.
func earlyDeletionBookings(reps []cost.DeletionReport) []cost.Booking {
	var out []cost.Booking
	for _, rep := range reps {
		out = append(out, rep.EarlyDeletionBookings()...)
	}
	return out
}

// printOverruns warns on errW of each budget overs says what (the early
// deletion it booked) took, or left, over its cost limit. It refuses
// nothing: what is deleted is gone either way. The budget gate refuses the
// uploads after it (#1475).
func printOverruns(errW io.Writer, overs []cost.BudgetOverrun, what string) {
	for _, o := range overs {
		whose := fmt.Sprintf("project %q's cost budget", o.Project)
		if o.Project == "" {
			whose = "the global cost budget"
		}
		how := fmt.Sprintf("takes %s of %s over", whose, dollars(o.Limit))
		if !o.Crossed {
			how = fmt.Sprintf("adds to %s of %s, which was already over", whose, dollars(o.Limit))
		}
		_, _ = fmt.Fprintf(errW, "⚠️  Budget: %s (%s) %s: %s accrued in its window. `cargoship budget status` shows it.\n",
			what, money(o.Booked), how, money(o.Accrued))
	}
}

// money is a as cost output gives an amount: its net cost, which budgets
// count, with its list cost and savings beside it when contract pricing is
// configured or it has savings.
func money(a pricelist.Amount) string {
	digits := 2
	if math.Abs(a.NetCost) < 0.01 {
		digits = 6
	}
	return newListNetView(contractConfigured(), digits, a).text(a)
}

// plural is one when n is 1, else many.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// sumValues is the sum of m's values.
func sumValues[K comparable](m map[K]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}
