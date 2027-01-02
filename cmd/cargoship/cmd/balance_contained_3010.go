package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// balanceContainedIssue is the issue a balance's refusal of an object that
// isn't its upload's names.
const balanceContainedIssue = "https://github.com/scttfrdmn/cargoship/issues/3010"

// balanceOwnRoots returns the roots a balance of upload m, read under
// prefix, takes as that upload's own: its upload root there (uploadRoots).
// Every chunk an upload, a sync or a balance stores is in it (#3010).
func balanceOwnRoots(prefix string, m *manifest.Manifest) []string {
	return uploadRoots(prefix, m.UploadID)
}

// balanceTakenKeys returns, sorted, each once, the keys of the chunks of m
// that a balance takes as its upload's own (manifest.EntryOwners.Own),
// resolved as the balance resolves them (manifest.ResolveObjectKey): those
// it moves files out of, and deletes once it vacates them. A file is moved
// only out of a chunk whose entry has its key, so a direct upload's files,
// which no chunk holds, are none.
func balanceTakenKeys(m *manifest.Manifest) []string {
	owners := manifest.NewEntryOwners(m)
	seen := map[string]bool{}
	for i := range m.Chunks {
		if k := m.Chunks[i].S3Key; k != "" && owners.Own(k) {
			seen[manifest.ResolveObjectKey(m.Prefix, m.Bucket, k)] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// ownRootOf returns the longest of own that key is under, "" for none.
func ownRootOf(own []string, key string) string {
	root := ""
	for _, o := range own {
		if strings.HasPrefix(key, o) && len(o) > len(root) {
			root = o
		}
	}
	return root
}

// balanceForeignKey is a chunk a manifest names as its upload's own that a
// balance refuses to move files out of, and why (chunkReadCheck.check).
type balanceForeignKey struct {
	key string
	// held is the root of another upload, whose manifest is stored there,
	// that it is in; "" for none.
	held string
	// nested is the upload root nested in the upload's own that it is in,
	// or beside, that holds what CargoShip writes in an upload's root, with
	// or without a manifest yet (nestedUploads); nil for none.
	nested *nestedTouch
}

// lineSafe reports whether s, a key or an upload ID from a listing, shows on
// one line as it is (termsafe.Line): no control character, nothing else a
// terminal acts on, and valid UTF-8. The #3079 review, round 2, 2: a key with
// a newline in it wrote a line of its own into a refusal, in its list and in
// its commands, which could name a key this upload reads in a command.
func lineSafe(s string) bool {
	return termsafe.Line(s) == s
}

// escapedKey follows a key, a root or an upload ID shown escaped
// (termsafe.Line), as it can't be shown on one line as it is (lineSafe): it
// says why no command names it.
const escapedKey = ", shown escaped: " + unsafeKeyWhy

// unsafeKeyWhy is why no command names a key shown escaped (escapedKey).
const unsafeKeyWhy = "it holds a character a terminal acts on, or bytes that aren't UTF-8, so no command here can " +
	"name it"

// keyCommand returns the command aws s3api op that names key in bucket with
// flag, as --key or --prefix; or, when key can't be shown on one line as it
// is (lineSafe), what it would be of, key shown escaped, and why no command
// names it. The #3079 review, round 3, 2: a command was built from the key,
// then escaped, so the command printed named another key.
func keyCommand(op, flag, bucket, key string) string {
	if !lineSafe(key) {
		return "a " + op + " of s3://" + bucket + "/" + termsafe.Line(key) + " (" + strings.TrimPrefix(escapedKey, ", ") + ")"
	}
	return "aws s3api " + op + " --bucket " + shellarg.Quote(bucket) + " " + flag + " " + shellarg.Quote(key)
}

// firstLineSafe returns the first of keys that shows on one line as it is
// (lineSafe), for a command that checks it, or keys[0] when none does.
func firstLineSafe(keys []string) string {
	if i := slices.IndexFunc(keys, lineSafe); i >= 0 {
		return keys[i]
	}
	return keys[0]
}

// chunkReadCheck checks the keys of the chunks a balance of m, read under
// prefix in bucket from src, takes as its upload's own (#3010), before it
// plans (refuse). It keeps what it listed, so each root is listed once. It is
// not safe for concurrent use: the balance checks one chunk at a time. A
// chunk is read at its key alone (pipeline.InspectSourceChunks): since
// v0.58.0 a manifest records no other key for it (#3168).
type chunkReadCheck struct {
	client         nestedListAPI
	bucket, prefix string
	m              *manifest.Manifest
	src            manifest.ManifestSource
	own, trees     []string
	chunks         []string
	stored         *manifest.StoredUploads
	// srcRoot is the root src is in, which holds a manifest, so
	// StoredUploads.Holding lists no root of a key beyond it.
	srcRoot string
	// objects is the keys of what is under each of listed, the roots
	// listed whole.
	objects map[string]bool
	listed  []string
}

// newChunkReadCheck is the chunkReadCheck of a balance of m, read under prefix
// in bucket from src, that lists with client.
func newChunkReadCheck(client nestedListAPI, bucket, prefix string, m *manifest.Manifest,
	src manifest.ManifestSource) *chunkReadCheck {
	r := &chunkReadCheck{client: client, bucket: bucket, prefix: prefix, m: m, src: src,
		own: balanceOwnRoots(prefix, m), trees: []string{manifest.UploadsPrefix(prefix)}, chunks: balanceTakenKeys(m),
		stored: manifest.NewStoredUploads(client, bucket), objects: map[string]bool{}}
	if i := strings.LastIndex(src.Key, "/"); i >= 0 && manifest.IsManifestObjectName(src.Key[i+1:]) {
		r.srcRoot = src.Key[:i+1]
	}
	return r
}

// refuseBalanceForeign returns the refusal of a balance of m, read under
// prefix in bucket from src with client, when m names as its upload's own a
// chunk that may be another upload's (#3010), or that it can't tell is
// none; nil otherwise (chunkReadCheck.refuse).
func refuseBalanceForeign(ctx context.Context, client nestedListAPI, bucket, prefix string,
	m *manifest.Manifest, src manifest.ManifestSource) error {
	return newChunkReadCheck(client, bucket, prefix, m, src).refuse(ctx)
}

// refuse returns the refusal of the balance when its manifest names as its
// upload's own a chunk that may be another upload's (#3010), or that it
// can't tell is none; nil otherwise. It is checked before the balance plans
// anything. A balance moved such a chunk's files into the upload, stored the
// upload's manifest naming them, and deleted the chunk once it was vacated:
// a manifest planted by anyone who may write under the prefix (#1505) had it
// take another dataset's chunk, silently, exit 0. A chunk is refused:
//
//   - when its key is outside the upload's own roots (balanceOwnRoots), as
//     placeKey places it, as delete and dataset prune place what they remove
//     (#2653, #2662);
//   - when its key is in the root of another upload whose manifest is
//     stored there (manifest.StoredUploads.Holding);
//   - when its key is in, or beside, an upload root nested in the upload's
//     own that holds what CargoShip writes in an upload's root
//     (nestedUploads, #2877), as an upload still storing its first chunks
//     holds them before it stores its manifest (the #3010 review, round 2,
//     2).
//
// A listing that fails refuses the balance too, naming the prefixes
// s3:ListBucket must cover for the check to run (round 2, 5; round 3, 2).
func (r *chunkReadCheck) refuse(ctx context.Context) error {
	var found []balanceForeignKey
	var in []string
	for _, k := range r.chunks {
		if !placeKey(r.own, r.trees, k).own {
			found = append(found, balanceForeignKey{key: k})
			continue
		}
		in = append(in, k)
	}
	more, err := r.check(ctx, in)
	if err != nil {
		return r.unlisted(in, err)
	}
	found = append(found, more...)
	if len(found) > 0 {
		slices.SortStableFunc(found, func(a, b balanceForeignKey) int { return cmp.Compare(a.key, b.key) })
		return balanceForeignRefusal(r.bucket, r.m.UploadID, r.own[0], r.src.Key, found)
	}
	return nil
}

// holdingRoots returns the roots StoredUploads.Holding may list for key:
// each UploadRootsOf gives, up to the root the manifest the balance read is
// in, which holds it, so Holding lists no root after it.
func (r *chunkReadCheck) holdingRoots(key string) []string {
	var roots []string
	for _, root := range manifest.UploadRootsOf(key) {
		roots = append(roots, root)
		if root == r.srcRoot {
			break
		}
	}
	return roots
}

// nested returns the look for an upload root nested in the upload's own for
// keys, and the roots of its own it lists for them.
func (r *chunkReadCheck) nested(keys []string) (*nestedUploads, []string) {
	n := newNestedUploads(r.prefix, keys, r.own)
	var roots []string
	for _, o := range n.own {
		if hasKeyUnder(keys, o) {
			roots = append(roots, o)
		}
	}
	return n, roots
}

// check returns the chunks at keys refused (refuse).
func (r *chunkReadCheck) check(ctx context.Context, keys []string) ([]balanceForeignKey, error) {
	var found []balanceForeignKey
	refused := map[string]bool{}
	for _, k := range keys {
		held, err := r.stored.Holding(ctx, k)
		if err != nil {
			return nil, err
		}
		if held != "" && !slices.Contains(r.own, held) {
			found = append(found, balanceForeignKey{key: k, held: held})
			refused[k] = true
		}
	}
	n, roots := r.nested(keys)
	if err := r.list(ctx, roots); err != nil {
		return nil, err
	}
	seen := nestedSeen{objectRoots: r.listed}
	for k := range r.objects {
		if hasPrefixIn(k, roots) {
			seen.objects = append(seen.objects, k)
		}
	}
	if err := n.lookObjects(ctx, r.client, r.bucket, keys, seen, false); err != nil {
		return nil, err
	}
	for _, k := range keys {
		if refused[k] {
			continue
		}
		if t := n.touching([]string{k}); len(t.roots) > 0 {
			found = append(found, balanceForeignKey{key: k, nested: &t.roots[0]})
		}
	}
	return found, nil
}

// hasPrefixIn reports whether key is under one of roots.
func hasPrefixIn(key string, roots []string) bool {
	return slices.ContainsFunc(roots, func(r string) bool { return strings.HasPrefix(key, r) })
}

// list lists each of roots whole, unless it is under one listed already.
func (r *chunkReadCheck) list(ctx context.Context, roots []string) error {
	var todo []string
	for _, root := range roots {
		if !hasPrefixIn(root, r.listed) && !slices.Contains(todo, root) {
			todo = append(todo, root)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	listed, err := listObjectsUnder(ctx, r.client, r.bucket, todo)
	if err != nil {
		return err
	}
	for k := range listed {
		r.objects[k] = true
	}
	r.listed = append(r.listed, todo...)
	return nil
}

// unlisted is the refusal of the balance when a listing that tells whether
// a chunk at one of keys is another upload's failed with err
// (balanceUnlisted): it names each prefix the check lists for them, the
// outermost of them, so that s3:ListBucket on those, and what is under them,
// lets it run (the #3010 review, round 3, 2).
func (r *chunkReadCheck) unlisted(keys []string, err error) error {
	_, roots := r.nested(keys)
	for _, k := range keys {
		roots = append(roots, r.holdingRoots(k)...)
	}
	return balanceUnlisted(r.bucket, r.m.UploadID, outermostRoots(roots), err)
}

// outermostRoots returns roots, each once, in order, less each under another
// of them.
func outermostRoots(roots []string) []string {
	var out []string
	for _, r := range roots {
		if !slices.Contains(out, r) && !slices.ContainsFunc(roots, func(o string) bool {
			return o != r && strings.HasPrefix(r, o)
		}) {
			out = append(out, r)
		}
	}
	return out
}

// balanceUnlisted is the refusal of the balance of upload id in bucket when
// a listing that tells whether a chunk its manifest names is another
// upload's failed with err: what to allow, s3:ListBucket on roots, the
// prefixes it lists, for the balance to run (the #3010 review, round 2, 5;
// round 3, 2).
func balanceUnlisted(bucket, id string, roots []string, err error) error {
	prefixes, them := "prefixes", "them"
	if len(roots) == 1 {
		prefixes, them = "prefix", "it"
	}
	return fmt.Errorf("refusing to balance upload %s, so nothing was read or written: unable to tell whether a chunk "+
		"its manifest names as this upload's own is another upload's (%s): %w. A balance lists each upload root a "+
		"chunk is in, and what is in it, for another upload stored there, before it plans. Allow s3:ListBucket on "+
		"the %s %s, and those under %s, and run the balance again, as a dry run first: with that, it goes on unless "+
		"a chunk is another upload's, and names any that is", id, balanceContainedIssue, err,
		prefixes, joinAnd(balanceRootURLs(bucket, roots)), them)
}

// balanceForeignRefusal is the refusal of the balance of upload id in
// bucket, whose own root is root and whose manifest is the object at
// manifestKey, over found, the chunks its manifest names as its own that
// may be another upload's: each named, the first ten, with where it is,
// then how to tell whether the manifest is genuine and whose each root
// holds, with the commands that check it, and what to do either way.
func balanceForeignRefusal(bucket, id, root, manifestKey string, found []balanceForeignKey) error {
	var b strings.Builder
	fmt.Fprintf(&b, "refusing to balance upload %s, so nothing was read or written: its manifest names %d "+
		"chunk(s) as this upload's own, which a balance would move files out of and delete once it vacated "+
		"them, that may be another upload's. CargoShip stores an upload's chunks in its own root, s3://%s/%s, "+
		"and in no other upload's root nested in it, and a manifest rewritten by anyone who may write under "+
		"the prefix can name another dataset's chunks (%s):", id, len(found), bucket, termsafe.Line(root),
		balanceContainedIssue)
	// The #3079 review, round 2, 2: each key and root is shown on one line
	// (termsafe.Line), as a manifest or a listing may hold any; one that
	// isn't as it is gets no command, which couldn't name it (keyCommand,
	// nestedTouched.checks; round 3, 2).
	show := termsafe.Line
	var checked nestedTouched
	check := func(r string) {
		if !slices.ContainsFunc(checked.roots, func(t nestedTouch) bool { return t.root == r }) {
			checked.roots = append(checked.roots, nestedTouch{root: r})
		}
	}
	for i, f := range found {
		if i == 10 {
			fmt.Fprintf(&b, "\n  ... and %d more", len(found)-10)
			break
		}
		name := "s3://" + bucket + "/" + show(f.key)
		switch r := uploadRootIn(f.key); {
		case f.nested != nil:
			fmt.Fprintf(&b, "\n  - %s: that is in, or beside, s3://%s/%s, an upload root inside this upload's own that "+
				"holds %s; an upload still storing there holds its chunks before its manifest", name, bucket,
				show(f.nested.root), show(f.nested.holding()))
			check(f.nested.root)
		case f.held != "":
			fmt.Fprintf(&b, "\n  - %s: that is in s3://%s/%s, the root of another upload, whose manifest is stored there",
				name, bucket, show(f.held))
			check(f.held)
		case r != "":
			fmt.Fprintf(&b, "\n  - %s: outside this upload's root, in the upload root s3://%s/%s", name, bucket, show(r))
			check(r)
		default:
			fmt.Fprintf(&b, "\n  - %s: outside this upload's root, in no upload root", name)
		}
	}
	fmt.Fprintf(&b, "\nTo tell whether the manifest is genuine: %s shows when it was last written, and CloudTrail's "+
		"PutObject events for that key say who wrote it. No release of CargoShip writes a manifest that names a chunk "+
		"outside its upload's root, or in another upload's root nested in it, so one that does was rewritten by "+
		"something else.", keyCommand("head-object", "--key", bucket, manifestKey))
	if len(checked.roots) > 0 {
		b.WriteString("\nTo tell what each root holds: cargoship list lists the upload stored there once it has saved " +
			"its final manifest, and fails on one still running or interrupted; aws s3 ls --recursive lists every " +
			"object there, and when each was written; aws s3api list-multipart-uploads lists a chunk still being " +
			"stored there:")
		checked.checks(&b, bucket)
	}
	fmt.Fprintf(&b, "\nWhat to do: don't balance this upload; no flag makes balance take those chunks, and nothing "+
		"needs a balance, which only evens out how an upload's files are spread over its shards. If the manifest "+
		"isn't genuine, the files it names in those chunks are another upload's, which a restore or verify of this "+
		"upload reads as its own: find out who rewrote it, and put back the manifest this upload's run wrote, from a "+
		"copy or an earlier object version you trust (%s lists those, when the bucket keeps them).",
		keyCommand("list-object-versions", "--prefix", bucket, manifestKey))
	return errors.New(b.String())
}

// keepVacated returns keys, the vacated chunks of the upload whose own roots
// are own, read under prefix in bucket, that a balance is to delete, less
// those it keeps (#3010): each outside own, outside, where another upload,
// or a dataset's compacted version that no manifest there names, may store
// an object (the #3010 review, round 2, and #2781, where delete keeps one); and each in, or beside, an upload root
// nested in own that holds what CargoShip writes in an upload's root
// (nestedUploads, #2877), kept, with the roots they touch, touched. It lists
// each of own one of keys is in, just before the deletes: a balance's check
// before it planned (refuseBalanceForeign) refused a chunk there, but an
// upload that began storing there since isn't. A listing that fails is err,
// and the caller keeps them all.
func keepVacated(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix string, own,
	keys []string) (rest, outside, kept []string, touched nestedTouched, err error) {
	var in []string
	for _, k := range keys {
		if ownRootOf(own, k) == "" {
			outside = append(outside, k)
		} else {
			in = append(in, k)
		}
	}
	if len(in) == 0 {
		return in, outside, nil, nestedTouched{}, nil
	}
	n := newNestedUploads(prefix, in, own)
	if err := n.lookObjects(ctx, client, bucket, in, nestedSeen{}, false); err != nil {
		return nil, nil, nil, nestedTouched{}, err
	}
	touched = n.touching(in)
	if len(touched.roots) == 0 {
		return in, outside, nil, touched, nil
	}
	for _, k := range in {
		if len(n.touching([]string{k}).roots) > 0 {
			kept = append(kept, k)
		} else {
			rest = append(rest, k)
		}
	}
	return rest, outside, kept, touched, nil
}

// keepVacatedOrSay is keepVacated, which it says on w: the chunks it keeps,
// each named, or, when it couldn't look, that it keeps them all, each
// named. It returns those a balance may delete.
func keepVacatedOrSay(ctx context.Context, w io.Writer, client s3.ListObjectsV2APIClient, bucket, prefix string, own,
	keys []string) []string {
	rest, outside, kept, touched, err := keepVacated(ctx, client, bucket, prefix, own, keys)
	if err != nil {
		printKeptUnlooked(w, bucket, own, keys, err)
		return nil
	}
	printKeptOutside(w, bucket, own, outside)
	printKeptNested(w, bucket, kept, touched)
	return rest
}

// printKeptUnlooked warns on w that a balance left keys, the chunks it
// vacated, in bucket, in place, as the look for an upload stored inside
// own, the upload's own roots, failed with err (keepVacated): each named,
// with the commands that check it, and when it may be removed by hand.
//
// The #3010 review, round 3, 1: it said to run the balance again, as a dry
// run first, to have it delete them, once s3:ListBucket was allowed. That
// can't work: the deletes run once the rebalanced manifest is stored (#903),
// which no longer names them, so no balance after this one sees them.
func printKeptUnlooked(w io.Writer, bucket string, own, keys []string, err error) {
	var b strings.Builder
	fmt.Fprintf(&b, "Warning: unable to look for an upload stored inside this upload's root (%s), which may hold some "+
		"of the %d vacated chunk(s), so each is left in place: %v. The rebalanced manifest no longer names them, so "+
		"no balance after this one deletes them, and each is billed until it is removed. The chunk(s) left:",
		nestedUploadsIssue, len(keys), err)
	listVacated(&b, bucket, keys)
	if len(keys) == 0 {
		_, _ = fmt.Fprintln(w, b.String())
		return
	}
	var roots []string
	for _, k := range keys {
		r := ownRootOf(own, k)
		if r == "" {
			r = uploadRootIn(k)
		}
		if r != "" && !slices.Contains(roots, r) {
			roots = append(roots, r)
		}
	}
	fmt.Fprintf(&b, "\nCheck each before you remove it: %s shows when it was written, and CloudTrail's PutObject "+
		"events say who wrote it, and so for each of the others.", keyCommand("head-object", "--key", bucket,
		firstLineSafe(keys)))
	if len(roots) > 0 {
		b.WriteString(" aws s3 ls --recursive lists every object in the root each is in, and when each was written, " +
			"any upload stored inside it, under uploads/<id>/ there, among them:")
		for _, r := range roots {
			if !lineSafe(r) { // the #3079 review, round 3, 2
				fmt.Fprintf(&b, "\n  s3://%s/%s%s", bucket, termsafe.Line(r), escapedKey)
				continue
			}
			fmt.Fprintf(&b, "\n  aws s3 ls --recursive %s", shellarg.Quote("s3://"+bucket+"/"+r))
		}
	}
	b.WriteString("\nIf another upload is stored where one is, or it was written after this upload's own chunks were, " +
		"leave it: it may be that upload's. Only once you are sure none is may you remove each by hand.")
	_, _ = fmt.Fprintln(w, b.String())
}

// balanceRootURLs returns the S3 URL of each of roots in bucket, each shown
// on one line (termsafe.Line, the #3079 review, round 3, 3), as a listing
// or a manifest may give any.
func balanceRootURLs(bucket string, roots []string) []string {
	urls := make([]string, len(roots))
	for i, r := range roots {
		urls[i] = "s3://" + bucket + "/" + termsafe.Line(r)
	}
	return urls
}

// listVacated writes each of keys in bucket, a line each: every one, as
// once the rebalanced manifest is stored nothing else names them (the #3010
// review, round 3, 1).
func listVacated(b *strings.Builder, bucket string, keys []string) {
	for _, k := range keys {
		fmt.Fprintf(b, "\n  - %s", vacatedItem(bucket, k))
	}
}

// vacatedItem is key in bucket as a list of vacated chunks names it: shown
// on one line, and, when it can't be as it is (lineSafe), escaped, with why
// no command names it (the #3079 review, round 3, 2).
func vacatedItem(bucket, key string) string {
	if !lineSafe(key) {
		return "s3://" + bucket + "/" + termsafe.Line(key) + escapedKey
	}
	return "s3://" + bucket + "/" + key
}

// printKeptOutside warns on w that a balance left outside, vacated chunks at
// keys outside own, the upload's own roots in bucket, in place
// (keepVacated): each named, with the commands that check it, and when it
// may be removed by hand.
func printKeptOutside(w io.Writer, bucket string, own, outside []string) {
	if len(outside) == 0 {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Warning: left %d vacated chunk(s) in place, at keys outside this upload's own root, s3://%s/%s: "+
		"the balance read each there, where a release before #1637 stored it, and another upload, or a dataset's "+
		"compacted version that no manifest there names, may store an object at that key, which a balance can't "+
		"tell from this upload's (%s). The chunk(s) left:", len(outside), bucket, termsafe.Line(own[0]),
		balanceContainedIssue)
	listVacated(&b, bucket, outside)
	var roots nestedTouched
	for _, k := range outside {
		if r := uploadRootIn(k); r != "" && !slices.ContainsFunc(roots.roots, func(t nestedTouch) bool { return t.root == r }) {
			roots.roots = append(roots.roots, nestedTouch{root: r})
		}
	}
	fmt.Fprintf(&b, "\nThe balance's new chunks hold the files it moved out of them, so this upload no longer names "+
		"them, and each is billed until it is removed. Check each before you remove it: %s shows when it was "+
		"written, and CloudTrail's PutObject events say who wrote it, and so for each of the others.",
		keyCommand("head-object", "--key", bucket, firstLineSafe(outside)))
	if len(roots.roots) > 0 {
		b.WriteString(" What else the upload root each is in holds: cargoship list lists the upload stored there once " +
			"it has saved its final manifest, and fails on one still running or interrupted, or on a dataset's " +
			"compacted version, which holds no manifest there; aws s3 ls --recursive lists every object there, and " +
			"when each was written; aws s3api list-multipart-uploads lists a chunk still being stored there:")
		roots.checks(&b, bucket)
	}
	b.WriteString("\nIf anything else is stored there, or it was written after this upload's own chunks were, leave " +
		"it: it may be another upload's. Only once you are sure nothing but this upload ever stored it may you " +
		"remove it by hand.")
	_, _ = fmt.Fprintln(w, b.String())
}

// printKeptNested warns on w that a balance left kept, vacated chunks in, or
// beside, the nested upload roots of touched in bucket (keepVacated), with
// those roots, the commands that check what each holds, and when the chunks
// may be removed by hand.
func printKeptNested(w io.Writer, bucket string, kept []string, touched nestedTouched) {
	if len(kept) == 0 {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Warning: left %d vacated chunk(s) in place, which may be another upload's: each is in, or beside, "+
		"an upload root inside this upload's own, uploads/<id>/ below it, that holds what CargoShip writes in an "+
		"upload's root, %s, and this upload's manifest named it as its own (%s, %s). The root(s):", len(kept),
		nestedMarks(false), balanceContainedIssue, nestedUploadsIssue)
	touched.list(&b, bucket, "\n  - ", "\n  ", termsafe.Line)
	b.WriteString("\nThe chunk(s) left:")
	listVacated(&b, bucket, kept)
	b.WriteString("\nThe balance's new chunks hold the files it moved out of them, so this upload no longer names them. " +
		"Check each root before you remove anything there. cargoship list lists an upload only once it has saved its " +
		"final manifest, and fails on one still running or interrupted; aws s3 ls --recursive lists every object a " +
		"root holds, and when each was written; aws s3api list-multipart-uploads lists a chunk still being stored " +
		"there; CloudTrail's PutObject events say who wrote them:")
	touched.checks(&b, bucket)
	b.WriteString("\nIf another upload is stored there, or anything there is recent, leave them: they are that " +
		"upload's. Only once you are sure none is may you remove them by hand.")
	_, _ = fmt.Fprintln(w, b.String())
}
