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
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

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
	// inRoot is, for one in no root of the prefix's own uploads/ trees and
	// not held, the upload root "<base>/uploads/<id>/" it is in, in any
	// spelling (manifest.UploadRootsOf), the deepest: a root of a dataset at
	// <base>, as one at the prefix above this one is under a prefix that
	// ends in "/uploads", whose version a prune compacted, or a chunk a
	// balance before #1637 stored there, which nothing here tells apart. No
	// flag deletes it (the #2769 review, round 4), and its line gives no
	// command that does: the operator checks who wrote the versions that
	// name it (round 8, finding 1). "" for one in no upload root.
	inRoot string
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
// merged chunk. Such a balanced upload is refused as any other (#2653 review
// round 4, finding 5), and no flag deletes the chunk where its key is in an
// upload root, as it is under the prefix "uploads" (the #2769 review, round
// 4): the operator removes it by hand once checked. So is any object whose
// key has uploads/<segment>/ in it, as a direct upload's file under a source
// directory named uploads has (round 5, finding 2): manifest.IsUploadIDSegment
// takes any segment, and keeping such an object errs to the safe side.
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
		at := placeKey(roots, trees, k) // #2735: as delete places it (containedKeys)
		if cleaned[k] || at.own {
			continue
		}
		o := prunedObject{key: k, by: by[k], keys: append([]string{k}, others[k]...)}
		o.placed(at)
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
		if len(of) == 0 || listed[p] {
			continue
		}
		at := placeKey(roots, trees, p)
		if at.own || !placeKey(roots, trees, of[0]).own {
			continue
		}
		o := prunedObject{key: p, by: by[of[0]], keys: []string{p}, priorOf: of[0], others: of}
		o.placed(at)
		out = append(out, o)
	}
	slices.SortFunc(out, func(a, b prunedObject) int { return cmp.Compare(a.key, b.key) })
	return out
}

// placed records at, where o's key lies (placeKey), in o: the ID of the
// upload whose root holds it under a name no manifest object has, or that it
// is that upload's manifest object.
func (o *prunedObject) placed(at keyPlace) {
	if at.inRoot() {
		o.root = at.id
	}
	o.manifestObject = at.manifestObject()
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
	// nested is what it keeps inside the pruned versions' own roots, as an
	// upload's stored there, flag or not (#2935); nil for nothing.
	nested *prunedNested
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
// doesn't store, by a HEAD of it, is nothing the prune deletes. Of any
// other, one in no upload's root refuses the prune, unless allowOutside,
// the flag that takes it (prunedOutsideJudgment.taken); and one in the root
// of an upload whose manifest is stored there, another upload's manifest
// object, or one in any other upload root, in any spelling and at any depth,
// is left in place (kept), flag or not, and refuses no prune (the #2769
// review, rounds 4 and 7). changed says what the prune changed so far, as a
// refusal says it.
//
// A root that holds no manifest may also be a run's that hasn't saved its
// first one (#1691), whose objects nothing here tells apart from a pruned
// ancestor's. Prune takes them as v0.54.0 did, as it takes the window from
// its checks to its deletes (relistUnchanged).
//
// #2935: and inside the pruned versions' own roots, the objects in the root
// of an upload stored there, and what its manifest names, are kept, read with
// kmsClient (prunedNested). A manifest there whose read is refused, or a
// listing of those roots that fails, refuses the prune.
func judgePrunedOutside(ctx context.Context, client *s3.Client, kmsClient *kms.Client, bucket, prefix, datasetID,
	changed string, plan *manifest.PrunePlan, all []*manifest.Manifest, allowOutside bool) (prunedOutsideJudgment, error) {
	var j prunedOutsideJudgment
	nested, err := judgePrunedNested(ctx, client, kmsClient, bucket, prefix, plan)
	if err != nil {
		return j, fmt.Errorf("refusing to prune dataset %s, so %s: unable to list the objects of the versions it removes, "+
			"to tell whether an upload is stored inside their roots (https://github.com/scttfrdmn/cargoship/issues/2935): %w",
			datasetID, changed, err)
	}
	if err := nested.refusal(bucket, datasetID, changed); err != nil {
		return j, err
	}
	j.nested = nested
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
	priors := plan.PrunablePriorKeys()
	// The pruned versions' own roots, in both of the prefix's trees. Not
	// the rooted ones, /p/uploads/<id>/ (the #2769 review, round 5, finding
	// 1): prune reads no version held rooted (refuseRootedPrune), so an
	// object there is another upload's, which no flag deletes.
	var pruned []string
	for _, m := range plan.Prune {
		pruned = append(pruned, uploadRoots(prefix, m.UploadID)...)
	}
	// The #2769 review, round 4, fix 2: the root of an upload other than
	// the pruned versions', and other than root's, the upload o's own key is
	// in, that key k is in, which no flag deletes in; "" for none.
	elsewhere := func(k, root string) string {
		r := uploadRootIn(k)
		if r == "" || len(underRoots([]string{k}, pruned)) > 0 {
			return ""
		}
		if root != "" {
			own := uploadRoots(prefix, root)
			if c := manifest.CleanedFilesRoot(prefix, root); c != "" {
				own = append(own, strings.TrimSuffix(c, "files/"))
			}
			if len(underRoots([]string{k}, own)) > 0 {
				return ""
			}
		}
		return r
	}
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
				// The #2769 review, round 4, fix 2: a compacted ancestor's,
				// kept only where S3 stores it in another upload root.
				objs, err := keptElsewhere(o, at, priors, elsewhere, func(k string) (bool, error) {
					_, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(k)})
					switch {
					case manifest.IsNotFound(err):
						return false, nil
					case err != nil:
						return false, unable(k, "whether S3 stores", err)
					}
					return true, nil
				}, func(keys []string) (bool, error) {
					held, err := storesAny(ctx, client, bucket, keys)
					if err != nil {
						return false, unable(o.key, "whether S3 stores", err)
					}
					return held, nil
				})
				if err != nil {
					return j, err
				}
				found = append(found, objs...)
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
			// The #2769 review, round 4: or in an upload root that holds
			// none, in any spelling, a dataset's at a prefix above this one,
			// whose version a prune compacted, or a balance's chunk before
			// #1637, which nothing here tells apart, so no flag deletes it.
			// Rounds 1 to 3 asked whether another root of its tree holds a
			// manifest, with a LIST of each spelling of each tree: each round
			// found another the flag deleted, and a LIST S3 refused refused a
			// prune v0.54.0 ran.
			// Round 4, fix 2: at any key S3 stores it at.
			for i := 0; held == "" && o.inRoot == "" && i < len(o.stored); i++ {
				o.inRoot = elsewhere(o.stored[i], "")
			}
		}
		found = append(found, o)
	}
	// The #2769 review, round 7, finding 3: refused only where the flag
	// would take something. An object only ever kept, another upload's
	// (prunedObject.another), is listed as Not deleted, and the prune goes
	// on, flag or not: every balanced chunk's prior key under the prefix
	// "uploads" is one, and a genuine dataset there needed the flag on every
	// run, to delete nothing, where v0.54.0 went on.
	if takes := slices.DeleteFunc(slices.Clone(found), prunedObject.another); len(takes) > 0 && !allowOutside {
		return j, prunedOutsideRefusal(bucket, prefix, datasetID, changed, takes)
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

// keptElsewhere judges o, an object in o.root, the root of an upload under
// the prefix that holds no manifest, at at, the keys a prune deletes it at:
// a compacted ancestor's, deleted at each of them, unless S3 stores it at
// one in another upload root (elsewhere), as a balanced chunk's prior key
// under a prefix that ends in /uploads is in a root of the dataset one level
// up (the #2769 review, round 4, fix 2). It returns what of o is kept: each
// such prior key, as an object of its own at that key alone, so that o is
// deleted at its others, its own key, twin and cleaned copy, as v0.54.0
// deleted it (round 6, finding 1); or, where S3 stores it at another such
// key, which no release stored a copy at, o, kept at every key. A prior key
// is deleted only when none of the chunk's other keys holds it
// (deletablePriors), so one is left out when holds says one does (round 6,
// finding 2): an object there had every prune without the flag refused,
// where v0.54.0 neither deleted nor refused. Kept at every key, o is named at
// each S3 stores it at (round 7, finding 1). stores reports whether S3
// stores an object at a key, by a HEAD of it.
func keptElsewhere(o prunedObject, at []string, priors map[string][]string, elsewhere func(k, root string) string,
	stores func(k string) (bool, error), holds func(keys []string) (bool, error)) ([]prunedObject, error) {
	var priorAt []prunedObject
	whole := false
	storedAt := map[string]bool{}
	for _, k := range at {
		r := elsewhere(k, o.root)
		if r == "" {
			continue
		}
		of, isPrior := priors[k]
		if isPrior && k != o.key {
			held, err := holds(of)
			if err != nil {
				return nil, err
			}
			if held {
				continue
			}
		}
		ok, err := stores(k)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		storedAt[k] = true
		if !isPrior || k == o.key {
			whole = true
			continue
		}
		priorAt = append(priorAt, prunedObject{key: k, by: o.by, keys: []string{k}, stored: []string{k},
			priorOf: o.key, others: of, inRoot: r})
	}
	if !whole {
		return priorAt, nil
	}
	// Round 7, finding 1: kept at every key, it is named at each S3 stores
	// it at, its own key in o.root, twin and cleaned copy too, each with how
	// to remove it: only those in another root were, so the object at its
	// own was left billed and named nowhere.
	for _, k := range at {
		if !storedAt[k] && elsewhere(k, o.root) == "" {
			ok, err := stores(k)
			if err != nil {
				return nil, err
			}
			storedAt[k] = ok
		}
		if storedAt[k] {
			o.stored = append(o.stored, k)
		}
	}
	for _, k := range o.stored {
		if o.inRoot = elsewhere(k, o.root); o.inRoot != "" {
			break
		}
	}
	return []prunedObject{o}, nil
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

// another reports whether o is another upload's, which no flag deletes: in
// the root of an upload whose manifest is stored there, at any depth, or its
// manifest object, or in any other upload root outside the prefix's
// own trees (inRoot).
func (o prunedObject) another() bool {
	return o.live || o.manifestObject || o.held != "" || o.inRoot != ""
}

// uploadRootIn returns the deepest upload root key is in, in any spelling
// (manifest.UploadRootsOf), "<base>/uploads/<id>/" with <id> an upload ID's
// shape; "" for none (the #2769 review, round 4).
func uploadRootIn(key string) string {
	for _, r := range manifest.UploadRootsOf(key) {
		if !strings.HasPrefix(key, r) {
			continue
		}
		dir := strings.TrimSuffix(r, "/")
		if manifest.IsUploadIDSegment(dir[strings.LastIndex(dir, "/")+1:]) {
			return r
		}
	}
	return ""
}

// leave returns keys, what a prune under prefix deletes, less j.kept at
// every key a prune deletes them at (prunedObject.keys), their legacy
// slashed twin (manifest.LegacySlashedKey) and the copy a resume kept under
// the prefix cleaned (manifest.CleanedCopyKey) among them, and less what
// j.nested keeps (#2935).
func (j prunedOutsideJudgment) leave(prefix string, keys []string) []string {
	keys = j.nested.leave(keys)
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
	if n := storedCount(j.taken); n > 0 && since == "" {
		_, _ = fmt.Fprintf(w, "  Outside: %d object(s) the pruned versions' manifests name in no upload's root, which "+
			"--allow-outside-objects deletes with them (#2662):\n", n)
		list(j.taken)
	}
	if n := storedCount(j.kept); n > 0 {
		in := "in the uploads/<id>/ of another upload whose manifest is stored there, or its manifest"
		// The #2769 review, round 4. Round 8, finding 1: a root asked of no
		// manifest is asked only at the object's own key, and one that holds
		// none may still hold a dataset's data, so neither is said.
		if slices.ContainsFunc(j.kept, func(o prunedObject) bool { return o.inRoot != "" }) {
			in += ", or in another upload root, whose dataset's data it may be: a version a prune compacted still " +
				"reads its ancestors' chunks in their roots once their manifests are gone"
		}
		balance := ""
		if slices.ContainsFunc(j.kept, func(o prunedObject) bool { return o.priorOf != "" }) {
			balance = " A balance --execute of a release from v0.42.0 to v0.51.1 under the prefix \"uploads\" stored " +
				"its chunks at the key a release before #1637 read them at, which is in such a root, so a genuine " +
				"one's are listed here too."
		}
		_, _ = fmt.Fprintf(w, "  Not deleted%s: %d object(s) the pruned versions' manifests name %s, which prune never "+
			"deletes, flag or not (#2662).%s A version that names another upload's objects may have been planted by "+
			"anyone who may write under the prefix: check who wrote the versions that name one before you remove "+
			"it by hand:\n", since, n, in, balance)
		list(j.kept)
	}
	j.nested.print(w, bucket, since) // #2935
}

// warnKept says on w, stderr, what print lists as Not deleted, j.kept, in
// bucket, as a warning: a version that names another upload's objects may
// have been planted, and the prune exits 0 (#2795). The listing is on
// stdout, so a scheduled prune --force that checks its exit code, and
// mails its stderr, never saw it. since is print's. It names the first
// object, and is written so it can't act on the terminal (terminalSafe):
// the keys are what a manifest names.
func (j prunedOutsideJudgment) warnKept(w io.Writer, bucket, since string) {
	j.nested.warn(w, bucket, since) // #2935
	n := storedCount(j.kept)
	if n == 0 {
		return
	}
	first := storedLines(bucket, j.kept)[0]
	balance := ""
	if slices.ContainsFunc(j.kept, func(o prunedObject) bool { return o.priorOf != "" }) {
		balance = " A genuine balance --execute of a release from v0.42.0 to v0.51.1 under the prefix \"uploads\" is " +
			"listed so too."
	}
	_, _ = fmt.Fprintln(w, terminalSafe(fmt.Sprintf("Warning: dataset prune: %d object(s) the pruned versions' "+
		"manifests name in another upload's root, or its manifest, were not deleted%s, the first %s. A version that "+
		"names another upload's objects may have been planted by anyone who may write under the prefix: check who "+
		"wrote the versions that name one (Not deleted, on stdout).%s", n, since, first, balance)))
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
			// The #2769 review: where one in an upload root that holds no
			// manifest is, and how to remove it, at this key (round 7,
			// finding 2).
			where := ""
			if o.inRoot != "" {
				where = ": " + keptWhere(bucket, k)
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
// refused, the objects judgePrunedOutside refuses, in bucket under prefix:
// those in no upload's root, which --allow-outside-objects takes, as it
// refuses none over another upload's (the #2769 review, round 7, finding 3).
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
		"--allow-outside-objects deletes those in no upload's root with the versions. Prune deletes no other "+
		"upload's, in the root of an upload whose manifest is stored there, at any depth under the prefix, or its "+
		"manifest, and refuses no prune over one: it leaves those in place, flag or not, and lists them as Not "+
		"deleted, in a dry run too. Nor does it delete one in any other upload root, in any spelling and at any "+
		"depth, outside this prefix's: it may be the data of a dataset at a prefix above this one, whose version a "+
		"prune compacted. It leaves it in place and lists it as Not deleted, with its root: check who wrote the "+
		"versions that name it before you remove it by hand. Any key with uploads/<segment>/ in it, "+
		"whatever the segment, is in such a root, as a direct upload's file under a source directory named "+
		"uploads is (<prefix>/web/uploads/logo/x.png)", datasetID, changed, storedCount(refused),
		manifest.UploadsPrefix(prefix))
	// #2769: and the one genuine layout of a prior key outside the roots.
	if slices.ContainsFunc(refused, func(o prunedObject) bool { return o.priorOf != "" }) {
		// The #2769 review, round 4: under the prefix "uploads" that key is
		// in an upload root, which no flag deletes in.
		b.WriteString(". A balance --execute of a release from v0.42.0 to v0.51.1 stored the chunks it made at the key " +
			"such a release read them at (#1637), under the prefix \"uploads\" or in a bucket named \"uploads\", and a " +
			"manifest planted under the prefix places that key by the prefix and bucket it records. Under the prefix " +
			"\"uploads\", that key is in an upload root, uploads/<id>/, so prune deletes no such chunk, and refuses " +
			"no prune over one: it lists it as Not deleted, and once you have checked that the versions are genuine " +
			"and the chunk theirs, you may remove it by hand. In a bucket named \"uploads\", --allow-outside-objects deletes " +
			"those in no upload's root with the versions")
	}
	b.WriteString(":")
	const where = "in no upload's root"
	n := 0
	for _, o := range refused {
		for _, k := range o.stored {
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

// keptWhere says where an object kept in an upload root outside the
// prefix's own trees (prunedObject.inRoot) is, in bucket, at key, one of
// its stored keys, which no flag deletes (the #2769 review, round 4). It
// names the root key is in (uploadRootIn), not the object's: keys of one
// object may be in different roots, or none, which is said kept with it
// (round 7, finding 2). It gives no command that deletes it, nor says the
// root holds no manifest (round 8, finding 1): only the root of the
// object's own key was asked, and a root that holds none may still hold a
// dataset's data, which a version a prune compacted reads there, while the
// versions that name it may have been planted to have it listed.
func keptWhere(bucket, key string) string {
	const check = "check who wrote the versions that name it before you remove it"
	root := uploadRootIn(key)
	if root == "" {
		return "in no upload's root, kept with the object at its key in an upload root: " + check
	}
	return fmt.Sprintf("in s3://%s/%s, an upload root of the dataset at s3://%s/%s, whose data it may be: %s",
		bucket, root, bucket, uploadRootBase(root), check)
}

// uploadRootBase returns the prefix of the dataset whose upload root root,
// "<base>/uploads/<id>/", is: "<base>/", or "" at a bucket root.
func uploadRootBase(root string) string {
	dir := strings.TrimSuffix(root, "/")
	dir = dir[:strings.LastIndex(dir, "/")+1]
	return strings.TrimSuffix(dir, "uploads/")
}
