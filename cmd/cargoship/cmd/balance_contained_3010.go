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
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// balanceContainedIssue is the issue a balance's refusal of an object that
// isn't its upload's names.
const balanceContainedIssue = "https://github.com/scttfrdmn/cargoship/issues/3010"

// balanceOwnRoots returns the roots a balance of upload m, read under
// prefix, takes as that upload's own: its upload roots there, in either
// spelling (uploadRoots), and, for one a release before v0.44.0 stored
// rooted, its rooted roots (manifest.RootedUploadRoots). Every chunk an
// upload, a sync or a balance stores is in one of them (#3010).
func balanceOwnRoots(prefix string, m *manifest.Manifest) []string {
	return append(uploadRoots(prefix, m.UploadID), manifest.RootedUploadRoots(m)...)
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

// balanceChunk is a chunk a balance takes as its upload's own
// (balanceTakenKeys): its key, and each key a balance may read it at, and
// delete it at once it vacates it (the #3010 review, round 2, 3): that key,
// then its alternates (manifest.ObjectKeys.Alternates), its pre-#1012
// slashed twin, its key before #1637 and its rooted twin, as
// pipeline.InspectSourceChunks and the move read it when S3 doesn't hold it
// at its key.
type balanceChunk struct {
	key string
	at  []string
}

// balanceReadKeys returns the chunks of m a balance takes, with the keys it
// may read each at, as the balance resolves them (pipeline's chunkKeys).
func balanceReadKeys(m *manifest.Manifest) []balanceChunk {
	keys := manifest.NewObjectKeys(m, m.Prefix)
	var out []balanceChunk
	for _, k := range balanceTakenKeys(m) {
		out = append(out, balanceChunk{key: k, at: append([]string{k}, keys.Alternates(k)...)})
	}
	return out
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

// counterpartRoot returns the upload root at at, a key a balance may read
// the chunk whose key is key at, that is to at what root, the upload's own
// root key is in, is to key: under the prefix "uploads", the bucket root's
// uploads/<id>/ for the key before #1637 of uploads/uploads/<id>/shard-0/…,
// where the same upload copied to the bucket root stores its objects. It is
// "" when at has no such root.
func counterpartRoot(root, key, at string) string {
	r, ok := strings.CutSuffix(at, strings.TrimPrefix(key, root))
	if !ok || !slices.Contains(manifest.UploadRootsOf(at), r) {
		return ""
	}
	return r
}

// balanceForeignKey is a chunk a manifest names as its upload's own that a
// balance refuses to move files out of, and why (refuseBalanceForeign).
type balanceForeignKey struct {
	key string
	// at is the other key a balance may read it at that is another
	// upload's, "" when that is its key.
	at string
	// held is the root of another upload, whose manifest is stored there,
	// that it is in; "" for none.
	held string
	// nested is the upload root nested in the upload's own that it is in,
	// or beside, that holds what CargoShip writes in an upload's root, with
	// or without a manifest yet (nestedUploads); nil for none.
	nested *nestedTouch
}

// refuseBalanceForeign returns the refusal of a balance of m, read under
// prefix in bucket from src with client, when m names as its upload's own a
// chunk that may be another upload's (#3010), or that it can't tell is
// none; nil otherwise. It is checked before the balance plans anything. A
// balance moved such a chunk's files into the upload, stored the upload's
// manifest naming them, and deleted the chunk once it was vacated: a
// manifest planted by anyone who may write under the prefix (#1505) had it
// take another dataset's chunk, silently, exit 0. A chunk is refused:
//
//   - when its key is outside the upload's own roots (balanceOwnRoots), as
//     placeKey places it, as delete and dataset prune place what they remove
//     (#2653, #2662);
//   - when its key, or another key the balance may read it at
//     (balanceReadKeys), is in the root of another upload whose manifest is
//     stored there (manifest.StoredUploads.Holding);
//   - when one of them is in, or beside, an upload root nested in the
//     upload's own, or in the counterpart of one of those at such another
//     key (counterpartRoot), that holds what CargoShip writes in an
//     upload's root (nestedUploads, #2877), as an upload still storing its
//     first chunks holds them before it stores its manifest (the #3010
//     review, round 2, 2).
//
// A listing that fails refuses it too, naming the prefixes s3:ListBucket
// must cover for the balance to run (round 2, 5).
func refuseBalanceForeign(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix string,
	m *manifest.Manifest, src manifest.ManifestSource) error {
	own := balanceOwnRoots(prefix, m)
	trees := manifest.UploadsPrefixes(prefix)
	var found []balanceForeignKey
	var in []balanceChunk
	var looked []string
	roots := slices.Clone(own) // the roots the look for a nested upload lists, of those a looked key is under
	for _, c := range balanceReadKeys(m) {
		if !placeKey(own, trees, c.key).own {
			found = append(found, balanceForeignKey{key: c.key})
			continue
		}
		in = append(in, c)
		root := ownRootOf(own, c.key)
		for _, at := range c.at {
			looked = append(looked, at)
			if ownRootOf(own, at) != "" {
				continue
			}
			if r := counterpartRoot(root, c.key, at); r != "" && !slices.Contains(roots, r) {
				roots = append(roots, r)
			}
		}
	}
	roots = slices.DeleteFunc(roots, func(r string) bool { return !hasKeyUnder(looked, r) })
	unlisted := func(err error) error { return balanceUnlisted(bucket, m.UploadID, roots, err) }

	stored := manifest.NewStoredUploads(client, bucket)
	refused := map[string]bool{}
	for _, c := range in {
		for _, at := range c.at {
			held, err := stored.Holding(ctx, at)
			if err != nil {
				return unlisted(err)
			}
			if held != "" && !slices.Contains(own, held) {
				found = append(found, balanceForeignKey{key: c.key, at: otherKey(at, c.key), held: held})
				refused[c.key] = true
				break
			}
		}
	}
	if len(looked) > 0 {
		n := newNestedUploads(prefix, looked, roots)
		if err := n.lookObjects(ctx, client, bucket, looked, nestedSeen{}, false); err != nil {
			return unlisted(err)
		}
		if len(n.touching(looked).roots) > 0 {
			for _, c := range in {
				if refused[c.key] {
					continue
				}
				for _, at := range c.at {
					if t := n.touching([]string{at}); len(t.roots) > 0 {
						found = append(found, balanceForeignKey{key: c.key, at: otherKey(at, c.key), nested: &t.roots[0]})
						break
					}
				}
			}
		}
	}
	if len(found) == 0 {
		return nil
	}
	slices.SortStableFunc(found, func(a, b balanceForeignKey) int { return cmp.Compare(a.key, b.key) })
	return balanceForeignRefusal(bucket, m.UploadID, own[0], src.Key, found)
}

// otherKey returns at when it isn't key, and "" when it is.
func otherKey(at, key string) string {
	if at == key {
		return ""
	}
	return at
}

// balanceUnlisted is the refusal of the balance of upload id in bucket when
// a listing that tells whether a chunk its manifest names is another
// upload's failed with err: what to allow, s3:ListBucket on roots, the
// prefixes it lists, for the balance to run (the #3010 review, round 2, 5).
func balanceUnlisted(bucket, id string, roots []string, err error) error {
	return fmt.Errorf("refusing to balance upload %s, so nothing was read or written: unable to tell whether a chunk "+
		"its manifest names as this upload's own is another upload's (%s): %w. A balance lists each upload root a "+
		"chunk may be read at, and what is in it, for another upload stored there, before it plans. Allow "+
		"s3:ListBucket on the prefixes %s, and those under them, and run the balance again, as a dry run first: with "+
		"that, it goes on unless a chunk is another upload's, and names any that is", id, balanceContainedIssue, err,
		joinAnd(balanceRootURLs(bucket, roots)))
}

// balanceForeignRefusal is the refusal of the balance of upload id in
// bucket, whose own root is root and whose manifest is the object at
// manifestKey, over found, the chunks its manifest names as its own that
// may be another upload's: each named, the first ten, with where it is,
// then how to tell whether the manifest is genuine and whose each root
// holds, with the commands that check it, and what to do either way.
func balanceForeignRefusal(bucket, id, root, manifestKey string, found []balanceForeignKey) error {
	var b strings.Builder
	fmt.Fprintf(&b, "refusing to balance upload %s, so nothing was read or written: its manifest names %d chunk(s) as "+
		"this upload's own, which a balance would move files out of and delete once it vacated them, that may be "+
		"another upload's. CargoShip stores an upload's chunks in its own root, s3://%s/%s, and in no other upload's "+
		"root nested in it, and a manifest rewritten by anyone who may write under the prefix can name another "+
		"dataset's chunks (%s):", id, len(found), bucket, root, balanceContainedIssue)
	var checked nestedTouched
	check := func(r string) {
		if !slices.ContainsFunc(checked.roots, func(t nestedTouch) bool { return t.root == r }) {
			checked.roots = append(checked.roots, nestedTouch{root: r})
		}
	}
	elsewhere := false
	for i, f := range found {
		if i == 10 {
			fmt.Fprintf(&b, "\n  ... and %d more", len(found)-10)
			break
		}
		name := "s3://" + bucket + "/" + f.key
		if f.at != "" {
			name += ", which a balance may read at s3://" + bucket + "/" + f.at
			elsewhere = true
		}
		switch r := uploadRootIn(f.key); {
		case f.nested != nil:
			fmt.Fprintf(&b, "\n  - %s: that is in, or beside, s3://%s/%s, an upload root inside this upload's own that "+
				"holds %s; an upload still storing there holds its chunks before its manifest", name, bucket,
				f.nested.root, f.nested.holding())
			check(f.nested.root)
		case f.held != "":
			fmt.Fprintf(&b, "\n  - %s: that is in s3://%s/%s, the root of another upload, whose manifest is stored there",
				name, bucket, f.held)
			check(f.held)
		case r != "":
			fmt.Fprintf(&b, "\n  - %s: outside this upload's root, in the upload root s3://%s/%s", name, bucket, r)
			check(r)
		default:
			fmt.Fprintf(&b, "\n  - %s: outside this upload's root, in no upload root", name)
		}
	}
	fmt.Fprintf(&b, "\nTo tell whether the manifest is genuine: aws s3api head-object --bucket %s --key %s shows when it "+
		"was last written, and CloudTrail's PutObject events for that key say who wrote it. No release of CargoShip "+
		"writes a manifest that names a chunk outside its upload's root, or in another upload's root nested in it, so "+
		"one that does was rewritten by something else.", shellarg.Quote(bucket), shellarg.Quote(manifestKey))
	if elsewhere {
		b.WriteString(" A chunk a balance may read at another key, where a release before #1012 or #1637 stored " +
			"chunks, may be this upload's at its own key; but where S3 doesn't hold it there, the balance reads, and " +
			"takes, the object at the other key, which is another upload's.")
	}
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
		"copy or an earlier object version you trust (aws s3api list-object-versions --bucket %s --prefix %s lists "+
		"those, when the bucket keeps them).", shellarg.Quote(bucket), shellarg.Quote(manifestKey))
	return errors.New(b.String())
}

// keepVacated returns keys, the vacated chunks of the upload whose own roots
// are own, read under prefix in bucket, that a balance is to delete, less
// those it keeps (#3010): each outside own, outside, as at its key before
// #1637, where another upload, or a dataset's compacted version that no
// manifest there names, may store an object (the #3010 review, round 2, and
// #2781, where delete keeps one); and each in, or beside, an upload root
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
		var b strings.Builder
		fmt.Fprintf(&b, "Warning: unable to look for an upload stored inside this upload's root (%s), which may "+
			"hold some of the %d vacated chunk(s), so each is left in place: %v. Allow s3:ListBucket on the prefixes "+
			"%s, and those under them, and run the balance again, as a dry run first, to have it delete them; or "+
			"remove them by hand once you are sure no other upload is stored where they are. The chunk(s) left:",
			nestedUploadsIssue, len(keys), err, joinAnd(balanceRootURLs(bucket, own)))
		listVacated(&b, bucket, keys)
		_, _ = fmt.Fprintln(w, b.String())
		return nil
	}
	printKeptOutside(w, bucket, own, outside)
	printKeptNested(w, bucket, kept, touched)
	return rest
}

// balanceRootURLs returns the S3 URL of each of roots in bucket.
func balanceRootURLs(bucket string, roots []string) []string {
	urls := make([]string, len(roots))
	for i, r := range roots {
		urls[i] = "s3://" + bucket + "/" + r
	}
	return urls
}

// listVacated writes each of keys in bucket, the first ten, a line each.
func listVacated(b *strings.Builder, bucket string, keys []string) {
	for i, k := range keys {
		if i == 10 {
			fmt.Fprintf(b, "\n  ... and %d more", len(keys)-10)
			break
		}
		fmt.Fprintf(b, "\n  - s3://%s/%s", bucket, k)
	}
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
		"tell from this upload's (%s). The chunk(s) left:", len(outside), bucket, own[0], balanceContainedIssue)
	listVacated(&b, bucket, outside)
	var roots nestedTouched
	for _, k := range outside {
		if r := uploadRootIn(k); r != "" && !slices.ContainsFunc(roots.roots, func(t nestedTouch) bool { return t.root == r }) {
			roots.roots = append(roots.roots, nestedTouch{root: r})
		}
	}
	fmt.Fprintf(&b, "\nThe balance's new chunks hold the files it moved out of them, so this upload no longer names "+
		"them, and each is billed until it is removed. Check each before you remove it: aws s3api head-object "+
		"--bucket %s --key %s shows when it was written, and CloudTrail's PutObject events say who wrote it, and so "+
		"for each of the others.", shellarg.Quote(bucket), shellarg.Quote(outside[0]))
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
	touched.list(&b, bucket, "\n  - ", "\n  ")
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
