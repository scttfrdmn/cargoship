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

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// prunedObject is a data object a prune would delete, one a pruned version's
// manifest names, that is in none of the pruned versions' own roots (#2662).
type prunedObject struct {
	key string
	by  []string // the pruned versions whose manifests name it
	// keys are the keys the prune deletes it at: key, then the others an
	// earlier release stored such an object at (prunedOtherKeys), which it
	// deletes with it (#2732 review, finding 1).
	keys []string
	// stored are those of keys S3 stores, by a HEAD of each
	// (judgePrunedOutside).
	stored []string
	// root is the ID of the upload whose uploads/<id>/ under the prefix, in
	// either form, holds it, under a name no manifest object has; "" for an
	// object in no such root, or that is another upload's manifest object.
	root string
	// manifestObject is set for another upload's manifest object, which no
	// manifest names as data.
	manifestObject bool
	// live is set once the prune finds a manifest stored in that root
	// (refusePrunedOutside).
	live bool
	// held is, for one in no root of the prefix's own uploads/ trees, the
	// root of an upload whose manifest is stored there that it is in, at any
	// depth (manifest.StoredUploads.Holding): another dataset's upload at a
	// prefix inside this one, or, from the bucket root, at any prefix (#2732
	// review, finding 2).
	held string
	// upper is, for one in no root of the prefix's own uploads/ trees and in
	// none that holds a manifest, the root "<base>/uploads/<id>/" of another
	// tree it is in, which holds no manifest: a root of a dataset at <base>,
	// as one at the prefix above this one is under a prefix that ends in
	// "/uploads" (the #2769 review, finding 1). Of the roots it is in, the
	// one whose tree has a root that holds a manifest (upperLive), or else
	// the deepest (round 2, finding 1). "" for one in no such root.
	upper string
	// upperLive is, for one in such a root, a root of the same tree that
	// holds a manifest, final or partial: the dataset at <base> is stored, and
	// the object may be its data, as a version a prune compacted names its
	// pruned ancestors' in roots that hold none. No flag deletes it. "" when
	// no root of that tree holds one.
	upperLive string
	// upperTree is upper's tree, "<base>/uploads/".
	upperTree string
	// priorOf is, for a chunk's prior key (#1637) outside the pruned
	// versions' roots, the key of that chunk, which is in one of them, and
	// others its other keys, that key and its pre-#1012 twin
	// (manifest.PrunePlan.PrunablePriorKeys): the prune deletes the object at
	// the prior key only when none of them holds it (deletablePriors), so
	// one that does is no object it deletes (#2734). "" otherwise.
	priorOf string
	others  []string
}

// prunedOutside returns, sorted by key, the data objects of plan
// (manifest.PrunePlan.PrunableObjectKeys), read under prefix, that are in
// none of the pruned versions' roots: uploads/<id>/ in either form
// (uploadRoots), and, for a direct file a release before #2052 stored, its
// version's root under the prefix as path.Join cleaned it
// (manifest.ObjectKeys.InCleanedPrefix), which deletablePriors guards as
// before. A key under the prefix cleaned that is another upload's is read
// under the prefix as typed (#2088 review, H1), so it is in no root here. A manifest's keys are whatever its writer wrote, and one planted
// under the prefix by anyone who may PutObject named other objects of the
// bucket, which the operator's prune deleted (#2662).
//
// #2734: and the prior key (#1637) of each chunk in those roots that is
// outside them (prunedObject.priorOf). A version planted at a bucket root
// that claims a format before 2.1 and the bucket "uploads/<its id>" names a
// chunk "uploads/<its id>/<key>" in its own root, whose prior key, with that
// bucket stripped, is <key>: any object of the bucket. deletablePriors
// deleted it unless the object was at its key or an upload's manifest is
// stored in a root it is in.
//
// #2769: where a balance from v0.42.0 until #1637 stored a chunk too, under
// the prefix "uploads" or in a bucket named so, at
// "<prefix>/<id>/shard-N/chunk-rebalance-M.tar.zst". #2734 left that key to
// deletablePriors, as v0.54.0 did; under a prefix that ends in "/uploads" it
// is in the root of upload <id> of the dataset one level up, and the planter
// picks <id>, so a version planted there had prune delete that dataset's
// merged chunk. Such a balanced upload is refused as any other, and
// --allow-outside-objects takes it, as delete takes it (#2653 review round 4,
// finding 5).
func prunedOutside(prefix string, plan *manifest.PrunePlan) []prunedObject {
	var roots []string
	for _, m := range plan.Prune {
		roots = append(roots, uploadRoots(prefix, m.UploadID)...)
	}
	by := map[string][]string{}
	cleaned := map[string]bool{}
	for _, m := range plan.Prune {
		at := manifest.NewObjectKeys(m, m.Prefix)
		for _, k := range manifest.OwnObjectKeys(m, m.Prefix) {
			if !slices.Contains(by[k], m.UploadID) {
				by[k] = append(by[k], m.UploadID)
			}
			if at.InCleanedPrefix(k) {
				cleaned[k] = true
			}
		}
	}
	others := prunedOtherKeys(prefix, plan)
	trees := manifest.UploadsPrefixes(prefix)
	var out []prunedObject
	for _, k := range plan.PrunableObjectKeys() {
		if cleaned[k] || len(underRoots([]string{k}, roots)) > 0 {
			continue
		}
		o := prunedObject{key: k, by: by[k], keys: append([]string{k}, others[k]...)}
		o.root, o.manifestObject = rootIn(trees, k)
		out = append(out, o)
	}
	listed := map[string]bool{}
	for _, o := range out {
		for _, k := range o.keys {
			listed[k] = true
		}
	}
	priors := plan.PrunablePriorKeys()
	for _, p := range slices.Sorted(maps.Keys(priors)) {
		of := priors[p]
		// A direct file's key in the prefix cleaned, and a copy a resume
		// kept, have no other key: deletablePriors guards them as before.
		// A chunk outside the roots is judged above, its prior key with it
		// (prunedOtherKeys).
		if len(of) == 0 || listed[p] || len(underRoots([]string{p}, roots)) > 0 ||
			len(underRoots(of[:1], roots)) == 0 {
			continue
		}
		o := prunedObject{key: p, by: by[of[0]], keys: []string{p}, priorOf: of[0], others: of}
		o.root, o.manifestObject = rootIn(trees, p)
		out = append(out, o)
	}
	slices.SortFunc(out, func(a, b prunedObject) int { return cmp.Compare(a.key, b.key) })
	return out
}

// rootIn returns, for key, the ID of the upload whose root in one of trees,
// the prefix's uploads/ trees, holds it under a name no manifest object
// has, or that it is that upload's manifest object; "" and false for a key
// in no such root.
func rootIn(trees []string, key string) (root string, manifestObject bool) {
	for _, t := range trees {
		id, name, ok := manifest.UploadIDFromKey(t, key)
		if !ok || !manifest.IsUploadIDSegment(id) {
			continue
		}
		if manifest.IsManifestObjectName(name) {
			return "", true
		}
		return id, false
	}
	return "", false
}

// prunedOtherKeys maps each of plan's data objects (PrunableObjectKeys), read
// under prefix, to the other keys a prune deletes it at (pruneDeletionKeys),
// where an earlier release stored such an object: its pre-#1012 twin
// (prunedLegacyTwin), its prior key (manifest.PrunePlan.PrunablePriorKeys),
// and the copy a resume kept under the prefix with its // collapsed
// (manifest.PrunePlan.PrunableCleanedCopies). #2732 review, finding 1: the
// check of a data object outside the pruned versions' roots judged only its
// key, and S3 not storing that let a plant have prune delete another upload's
// object at one of these.
func prunedOtherKeys(prefix string, plan *manifest.PrunePlan) map[string][]string {
	out := map[string][]string{}
	priors := plan.PrunablePriorKeys()
	for _, prior := range slices.Sorted(maps.Keys(priors)) {
		if of := priors[prior]; len(of) > 0 {
			out[of[0]] = append(out[of[0]], prior)
		}
	}
	copies := plan.PrunableCleanedCopies()
	for _, k := range plan.PrunableObjectKeys() {
		if legacy, ok := prunedLegacyTwin(prefix, plan, k); ok {
			out[k] = append([]string{legacy}, out[k]...)
		}
		if c, _, ok := manifest.CleanedCopyKey(prefix, k); ok {
			if _, taken := copies[c]; taken {
				out[k] = append(out[k], c)
			}
		}
	}
	return out
}

// prunedLegacyTwin returns the pre-#1012 twin of key (manifest.LegacySlashedKey),
// a data object of plan read under prefix, that a prune deletes with it: one
// in an upload's root under the prefix, where a sync before #1012 stored a
// chunked archive's chunks, p//uploads/<id>/ for p/uploads/<id>/ (#1117),
// that no kept version names. #2732 review, finding 1: no release stored an
// object at the twin of a key outside every upload's root, so a prune deleted
// there only what a manifest that names such a key had it delete.
func prunedLegacyTwin(prefix string, plan *manifest.PrunePlan, key string) (string, bool) {
	if _, _, ok := manifest.UploadIDFromKey(manifest.UploadsPrefix(prefix), key); !ok {
		return "", false
	}
	legacy, ok := manifest.LegacySlashedKey(prefix, key)
	if !ok || plan.KeepObjectKeys[legacy] {
		return "", false
	}
	return legacy, true
}

// prunedOutsideJudgment is what judgePrunedOutside found of the objects a
// prune would delete outside the roots of the versions it removes, with
// --allow-outside-objects: none of them refuses the prune then.
type prunedOutsideJudgment struct {
	// taken are those in no upload's root, which the flag deletes with the
	// versions: a direct upload before v0.31.0 stored each file at
	// <prefix>/<path>.
	taken []prunedObject
	// kept are another upload's, which the flag never deletes: in the root
	// of an upload whose manifest is stored there, or its manifest object.
	kept []prunedObject
}

// judgePrunedOutside judges the data objects a prune of dataset datasetID,
// read under prefix in bucket, would delete that are outside every root a
// version it removes stores its objects in (prunedOutside, #2662). One that
// a manifest of all other than the pruned versions' names is kept: the
// prune never deletes it (keysNotNamedBy). Of the rest, one in the
// uploads/<id>/ of another upload of the prefix holding no manifest, final or
// partial, under any spelling a LIST of it shows
// (manifest.StoredUploads.Holding), is a pruned ancestor's, which a version
// an earlier prune compacted names (#1022), and is taken. One that S3
// doesn't store, by a HEAD of it, is nothing the prune deletes. Any other
// refuses the prune, unless allowOutside: one in no upload's root, which the
// flag takes (prunedOutsideJudgment.taken), and one in the root of an upload
// whose manifest is stored there, or another upload's manifest object, which
// it leaves in place (kept). changed says what the prune changed so far, as
// a refusal says it.
//
// A root that holds no manifest may also be a run's that hasn't saved its
// first one (#1691), whose objects nothing here tells apart from a pruned
// ancestor's. Prune takes them as v0.54.0 did, as it takes the window from
// its checks to its deletes (relistUnchanged).
func judgePrunedOutside(ctx context.Context, client *s3.Client, bucket, prefix, datasetID, changed string,
	plan *manifest.PrunePlan, all []*manifest.Manifest, allowOutside bool) (prunedOutsideJudgment, error) {
	var j prunedOutsideJudgment
	outside := prunedOutside(prefix, plan)
	if len(outside) == 0 {
		return j, nil
	}
	var keys []string
	for _, o := range outside {
		keys = append(keys, o.keys...)
	}
	free := map[string]bool{}
	for _, k := range keysNotNamedBy(keys, all, plan.Prune, prefix) {
		free[k] = true
	}
	unable := func(key, what string, err error) error {
		return fmt.Errorf("refusing to prune dataset %s, so %s: unable to tell %s s3://%s/%s, which a version it "+
			"removes names: %w", datasetID, changed, what, bucket, key, err)
	}
	stored := manifest.NewStoredUploads(client, bucket)
	trees := map[string]string{} // treeHolding's answer, by tree
	var found []prunedObject
	for _, o := range outside {
		// #2732 review, finding 1: at each key the prune deletes it at.
		at := slices.DeleteFunc(slices.Clone(o.keys), func(k string) bool { return !free[k] })
		if len(at) == 0 {
			continue
		}
		// #2734: an object at a prior key is deleted only when none of the
		// chunk's other keys holds it (deletablePriors).
		if o.priorOf != "" {
			held, err := storesAny(ctx, client, bucket, o.others)
			if err != nil {
				return j, unable(o.priorOf, "whether S3 stores", err)
			}
			if held {
				continue
			}
		}
		if o.root != "" {
			live, err := rootHoldsManifest(ctx, stored, o)
			if err != nil {
				return j, unable(o.key, "whether an upload's manifest is stored in the root of", err)
			}
			if !live {
				continue
			}
			o.live = true
		}
		for _, k := range at {
			_, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(k)})
			switch {
			case manifest.IsNotFound(err):
				continue
			case err != nil:
				return j, unable(k, "whether S3 stores", err)
			}
			o.stored = append(o.stored, k)
		}
		// The #2769 review, round 3, finding 3: the roots and trees of one
		// S3 stores, only. A LIST of them that S3 refused refused the prune
		// over a key that holds nothing, which v0.54.0 never did.
		if len(o.stored) == 0 {
			continue
		}
		if o.root == "" && !o.manifestObject {
			// #2732 review, finding 2: an upload's root at any depth, as
			// one stored at a prefix inside this one, whose manifest a key
			// here names as data, or whose objects.
			held, err := stored.Holding(ctx, o.key)
			if err != nil {
				return j, unable(o.key, "whether an upload's manifest is stored in a root of", err)
			}
			o.held = held
			// The #2769 review, finding 1: in a root of another tree
			// that holds no manifest, as a dataset's at the prefix above
			// this one, whose other roots may. Round 2, finding 1: of
			// every tree it is in, the deepest first, as a key there can be
			// in a root of a dataset's at q/uploads/<id>/uploads and in that
			// root, of the dataset at q, too.
			roots, ts := upperRoots(o.key)
			for i := 0; held == "" && i < len(roots); i++ {
				live, err := treesHolding(ctx, client, stored, bucket, ts[i], trees)
				if err != nil {
					return j, unable(o.key, "whether a manifest is stored in an upload root of the tree holding", err)
				}
				if i == 0 || live != "" {
					o.upper, o.upperTree, o.upperLive = roots[i], ts[i], live
				}
				if live != "" {
					break
				}
			}
		}
		found = append(found, o)
	}
	if len(found) > 0 && !allowOutside {
		return j, prunedOutsideRefusal(bucket, prefix, datasetID, changed, found)
	}
	for _, o := range found {
		if o.another() {
			j.kept = append(j.kept, o)
		} else {
			j.taken = append(j.taken, o)
		}
	}
	return j, nil
}

// storesAny reports whether S3 stores an object at any of keys in bucket, by
// a HEAD of each until one is found.
func storesAny(ctx context.Context, client *s3.Client, bucket string, keys []string) (bool, error) {
	for _, k := range keys {
		_, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(k)})
		switch {
		case manifest.IsNotFound(err):
			continue
		case err != nil:
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// another reports whether o is another upload's: in the root of an upload
// whose manifest is stored there, at any depth, or its manifest object, or
// in a root of a tree another of whose roots holds one (upperLive).
func (o prunedObject) another() bool {
	return o.live || o.manifestObject || o.held != "" || o.upperLive != ""
}

// upperRoots returns, for key, the upload roots it is in, deepest first,
// each "<base>/uploads/<id>/" (manifest.UploadRootsOf), and their trees,
// "<base>/uploads/"; none for a key in none (the #2769 review, finding 1,
// and round 2, finding 1).
func upperRoots(key string) (roots, trees []string) {
	for _, r := range manifest.UploadRootsOf(key) {
		if !strings.HasPrefix(key, r) {
			continue
		}
		dir := strings.TrimSuffix(r, "/")
		id := dir[strings.LastIndex(dir, "/")+1:]
		if !manifest.IsUploadIDSegment(id) {
			continue
		}
		roots, trees = append(roots, r), append(trees, strings.TrimSuffix(r, id+"/"))
	}
	return roots, trees
}

// treesHolding returns a root of tree, an uploads/ tree of bucket, or of
// another spelling of it (treeForms), that holds a manifest, final or
// partial, "" for none: a LIST of each spelling for its roots, one per 1,000,
// and one of each root until one holds one (manifest.StoredUploads), stored
// caching each, and listed each spelling's answer (the #2769 review, finding
// 1, and round 2, finding 2). Whether a manifest stored there names an object takes a GET of every
// one, so the prune doesn't ask that: a dataset at the tree's base is
// stored, and an object in one of its roots may be its data.
func treesHolding(ctx context.Context, client *s3.Client, stored *manifest.StoredUploads, bucket, tree string,
	listed map[string]string) (string, error) {
	for _, f := range treeForms(tree) {
		live, ok := listed[f]
		if !ok {
			var err error
			if live, err = treeHolding(ctx, client, stored, bucket, f); err != nil {
				return "", err
			}
			listed[f] = live
		}
		if live != "" {
			return live, nil
		}
	}
	return "", nil
}

// treeForms returns tree, "<base>/uploads/", and each other spelling of it
// a lister walks, manifest.UploadsPrefixes of its base (the #2769 review,
// round 2, finding 2): a dataset's manifests in q/uploads/ and a root of it
// in q//uploads/, as a version a prune compacted names its ancestors' at the
// keys they were stored at, are one dataset's. And the spellings a release
// before v0.44.0 stored the dataset at s3://b//q in, and its sync's,
// manifest.RootedUploadsPrefixes (round 3, finding 1), as delete lists them
// (#2141, #2545): /q/uploads/ and /q//uploads/, while a release since stores
// such a dataset's objects at the keys without the slash, as a balance or a
// resume does, and q's under the rooted spellings are that dataset's too.
func treeForms(tree string) []string {
	base := strings.TrimSuffix(tree, "uploads/")
	forms := []string{tree}
	for _, f := range append(manifest.UploadsPrefixes(base), manifest.RootedUploadsPrefixes(base)...) {
		if !slices.Contains(forms, f) {
			forms = append(forms, f)
		}
	}
	return forms
}

// treeHolding returns a root of tree that holds a manifest, as
// treesHolding asks of one spelling of it.
func treeHolding(ctx context.Context, client *s3.Client, stored *manifest.StoredUploads, bucket,
	tree string) (string, error) {
	p := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
		Prefix: aws.String(tree), Delimiter: aws.String("/")})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return "", fmt.Errorf("list s3://%s/%s: %w", bucket, tree, err)
		}
		for _, cp := range page.CommonPrefixes {
			root := aws.ToString(cp.Prefix)
			if !manifest.IsUploadIDSegment(strings.TrimSuffix(strings.TrimPrefix(root, tree), "/")) {
				continue
			}
			// A key in root asks Holding of root, and its twin.
			held, err := stored.Holding(ctx, root+manifest.ManifestFileNameGZ)
			if err != nil {
				return "", err
			}
			if held != "" {
				return held, nil
			}
		}
	}
	return "", nil
}

// leave returns keys, what a prune under prefix deletes, less j.kept at
// every key a prune deletes them at (prunedObject.keys), their legacy
// slashed twin (manifest.LegacySlashedKey) and the copy a resume kept under
// the prefix cleaned (manifest.CleanedCopyKey) among them.
func (j prunedOutsideJudgment) leave(prefix string, keys []string) []string {
	if len(j.kept) == 0 {
		return keys
	}
	drop := map[string]bool{}
	for _, o := range j.kept {
		drop[o.key] = true
		for _, k := range o.keys {
			drop[k] = true
		}
		if legacy, ok := manifest.LegacySlashedKey(prefix, o.key); ok {
			drop[legacy] = true
		}
		if c, _, ok := manifest.CleanedCopyKey(prefix, o.key); ok {
			drop[c] = true
		}
	}
	return slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return drop[k] })
}

// print says on w which objects outside the pruned versions' roots the
// prune deletes with --allow-outside-objects (j.taken) and which it leaves
// in place (j.kept), in bucket; since is "" at the plan, and says why they
// are said again just before the deletes.
func (j prunedOutsideJudgment) print(w io.Writer, bucket, since string) {
	list := func(objs []prunedObject) {
		lines := storedLines(bucket, objs)
		for i, l := range lines {
			if i == 10 {
				_, _ = fmt.Fprintf(w, "     ... and %d more\n", len(lines)-10)
				break
			}
			_, _ = fmt.Fprintf(w, "     - %s\n", l)
		}
	}
	upper := func(objs []prunedObject) bool {
		return slices.ContainsFunc(objs, func(o prunedObject) bool { return o.upper != "" })
	}
	if n := storedCount(j.taken); n > 0 && since == "" {
		// The #2769 review, finding 1: or in a root that holds none.
		in := "in no upload's root"
		if upper(j.taken) {
			in = "in no upload's root, or in one that holds no manifest, as each says,"
		}
		_, _ = fmt.Fprintf(w, "  Outside: %d object(s) the pruned versions' manifests name %s which "+
			"--allow-outside-objects deletes with them (#2662):\n", n, strings.TrimSuffix(in, ",")+",")
		list(j.taken)
	}
	if n := storedCount(j.kept); n > 0 {
		in := "in the uploads/<id>/ of another upload whose manifest is stored there, or its manifest"
		if upper(j.kept) {
			in += ", or in the root of an upload of a dataset whose manifest is stored in another of its roots"
		}
		_, _ = fmt.Fprintf(w, "  Not deleted%s: %d object(s) the pruned versions' manifests name %s: that upload's, "+
			"which prune never deletes (#2662):\n", since, n, in)
		list(j.kept)
	}
}

// storedCount is how many keys S3 stores the objects of objs at
// (prunedObject.stored).
func storedCount(objs []prunedObject) int {
	n := 0
	for _, o := range objs {
		n += len(o.stored)
	}
	return n
}

// storedLines says, for each key S3 stores an object of objs at, in bucket,
// which pruned version names it: by that key, or by the key the object has
// another key of (#2732 review, finding 1).
func storedLines(bucket string, objs []prunedObject) []string {
	var out []string
	for _, o := range objs {
		for _, k := range o.stored {
			// The #2769 review, finding 1: where one in a root of another
			// tree is.
			where := ""
			if o.upper != "" {
				where = ": " + upperWhere(bucket, k, o)
			}
			if o.priorOf != "" {
				out = append(out, fmt.Sprintf("s3://%s/%s (the key a release before #1637 read s3://%s/%s at, which "+
					"version %s names)%s", bucket, k, bucket, o.priorOf, strings.Join(o.by, ", "), where))
				continue
			}
			if k == o.key {
				out = append(out, fmt.Sprintf("s3://%s/%s (named by version %s)%s", bucket, k, strings.Join(o.by, ", "),
					where))
				continue
			}
			out = append(out, fmt.Sprintf("s3://%s/%s (another key of s3://%s/%s, which version %s names)%s", bucket, k,
				bucket, o.key, strings.Join(o.by, ", "), where))
		}
	}
	return out
}

// rootHoldsManifest reports whether an upload's manifest, final or partial,
// is stored in a root o is in, o.root's in either form among them
// (manifest.StoredUploads.Holding).
func rootHoldsManifest(ctx context.Context, stored *manifest.StoredUploads, o prunedObject) (bool, error) {
	root, err := stored.Holding(ctx, o.key)
	return root != "", err
}

// prunedOutsideRefusal is the refusal of the prune of dataset datasetID for
// refused, the objects judgePrunedOutside refuses, in bucket under prefix.
// changed says what the prune changed so far.
func prunedOutsideRefusal(bucket, prefix, datasetID, changed string, refused []prunedObject) error {
	var b strings.Builder
	fmt.Fprintf(&b, "refusing to prune dataset %s, so %s: it would delete %d data object(s) outside the roots the "+
		"versions it removes store their objects in, at keys their manifests name or at another key an earlier "+
		"release stored such an object at, which no other manifest here names "+
		"(https://github.com/scttfrdmn/cargoship/issues/2662). CargoShip has stored every upload's objects in its own "+
		"%s<id>/ since v0.31.0, and a version a prune compacted names its pruned ancestors' in theirs, which hold no "+
		"manifest; a manifest planted under the prefix by anyone who may write there can name any object of the "+
		"bucket. Find out who wrote those manifests before you change anything. A direct upload before v0.31.0 "+
		"stored each file at <prefix>/<path>: once you have checked that the manifests are genuine, "+
		"--allow-outside-objects deletes those in no upload's root with the versions. No flag deletes another "+
		"upload's, in the root of an upload whose manifest is stored there, at any depth under the prefix, or its "+
		"manifest: the flag leaves those "+
		"in place", datasetID, changed, storedCount(refused), manifest.UploadsPrefix(prefix))
	// #2769: and the one genuine layout of a prior key outside the roots.
	if slices.ContainsFunc(refused, func(o prunedObject) bool { return o.priorOf != "" }) {
		// The #2769 review, round 3, finding 2: or keeps them, where a
		// dataset is stored in the tree that key is in.
		b.WriteString(". A balance --execute of a release from v0.42.0 to v0.51.1 stored the chunks it made at the key " +
			"such a release read them at (#1637), under the prefix \"uploads\" or in a bucket named \"uploads\", and a " +
			"manifest planted under the prefix places that key by the prefix and bucket it records. That key is in an " +
			"upload root of a dataset at a prefix above this one: if the versions are genuine, --allow-outside-objects " +
			"deletes those with them, except where a manifest is stored in another root of that dataset's, as any " +
			"dataset's at the bucket root is under the prefix \"uploads\". No flag deletes one there, whose data it may " +
			"be: the flag leaves it in place and lists it as Not deleted, and once you have checked whose it is, you " +
			"remove it by hand, as each line below says")
	}
	b.WriteString(":")
	n := 0
	for _, o := range refused {
		where := "in no upload's root"
		switch {
		case o.live:
			where = fmt.Sprintf("in the uploads/<id>/ of upload %s, whose manifest is stored there", o.root)
		case o.manifestObject:
			where = "another upload's manifest object"
		case o.held != "":
			where = fmt.Sprintf("in s3://%s/%s, the root of an upload whose manifest is stored there", bucket, o.held)
		case o.upper != "":
			where = "" // upperWhere's, by key
		}
		for _, k := range o.stored {
			where := where
			if where == "" {
				where = upperWhere(bucket, k, o)
			}
			if n++; n == 11 {
				fmt.Fprintf(&b, "\n  ... and %d more", storedCount(refused)-10)
				return errors.New(b.String())
			}
			if o.priorOf != "" {
				// #2734.
				fmt.Fprintf(&b, "\n  - s3://%s/%s, the key a release before #1637 read s3://%s/%s at, which version %s "+
					"names: %s", bucket, k, bucket, o.priorOf, strings.Join(o.by, ", "), where)
				continue
			}
			if k == o.key {
				fmt.Fprintf(&b, "\n  - s3://%s/%s, named by version %s: %s", bucket, k, strings.Join(o.by, ", "), where)
				continue
			}
			// #2732 review, finding 1.
			fmt.Fprintf(&b, "\n  - s3://%s/%s, another key of s3://%s/%s, which version %s names: %s", bucket, k, bucket,
				o.key, strings.Join(o.by, ", "), where)
		}
	}
	return errors.New(b.String())
}

// upperWhere says where o, in a root of another tree that holds no manifest
// (prunedObject.upper), is, in bucket, at key, one of o.stored (the #2769
// review, finding 1). One a balance may have stored at its prior key, which
// no flag deletes there, is for the operator to remove by hand once checked
// (round 3, finding 2).
func upperWhere(bucket, key string, o prunedObject) string {
	base := strings.TrimSuffix(o.upperTree, "uploads/")
	if o.upperLive != "" {
		where := fmt.Sprintf("in s3://%s/%s, the root of an upload of the dataset at s3://%s/%s, which holds no "+
			"manifest, but whose upload s3://%s/%s does: that dataset's data, as a version a prune compacted names its "+
			"pruned ancestors' in roots that hold none, which no flag deletes", bucket, o.upper, bucket, base, bucket,
			o.upperLive)
		if o.priorOf != "" {
			where += fmt.Sprintf(", or a chunk a balance --execute of a release from v0.42.0 to v0.51.1 stored there: "+
				"once you have checked whose it is, remove it by hand: aws s3 rm %s", shellArg("s3://"+bucket+"/"+key))
		}
		return where
	}
	return fmt.Sprintf("in s3://%s/%s, the root of an upload of a dataset at s3://%s/%s, which holds no manifest, nor "+
		"does any other root there: a chunk a balance --execute of a release from v0.42.0 to v0.51.1 stored there, "+
		"or that dataset's, which nothing here tells apart", bucket, o.upper, bucket, base)
}
