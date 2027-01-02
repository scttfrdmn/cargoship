package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// prunedObject is a data object a prune would delete, one a pruned version's
// manifest names, that is in none of the pruned versions' own roots (#2662).
type prunedObject struct {
	key string
	by  []string // the pruned versions whose manifests name it
	// stored is key, where S3 stores it, by a HEAD of it
	// (judgePrunedOutside); empty where it doesn't.
	stored []string
	// root is the ID of the upload whose uploads/<id>/ under the prefix
	// holds it, under a name no manifest object has; "" for an object in no
	// such root, or that is another upload's manifest object.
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
	// ends in "/uploads", whose version a prune compacted. No flag deletes
	// it (the #2769 review, round 4), and its line gives no command that
	// does: the operator checks who wrote the versions that name it (round
	// 8, finding 1). "" for one in no upload root.
	inRoot string
}

// prunedOutside returns, sorted by key, the data objects of plan
// (manifest.PrunePlan.PrunableObjectKeys), read under prefix, that are in
// none of the pruned versions' roots, uploads/<id>/ (uploadRoots). A
// manifest's keys are whatever its writer wrote, and one planted under the
// prefix by anyone who may PutObject named other objects of the bucket,
// which the operator's prune deleted (#2662). Since v0.58.0 each object is at
// its one key (#3168).
//
// No flag deletes one whose key is in an upload root outside the prefix's
// own tree (the #2769 review, round 4): the operator removes it by hand once
// checked. So is any object whose key has uploads/<segment>/ in it, as a
// direct upload's file under a source directory named uploads has (round 5,
// finding 2): manifest.IsUploadIDSegment takes any segment, and keeping such
// an object errs to the safe side.
func prunedOutside(prefix string, plan *manifest.PrunePlan) []prunedObject {
	var roots []string
	for _, m := range plan.Prune {
		roots = append(roots, uploadRoots(prefix, m.UploadID)...)
	}
	by := map[string][]string{}
	for _, m := range plan.Prune {
		for _, k := range manifest.OwnObjectKeys(m, m.Prefix) {
			if !slices.Contains(by[k], m.UploadID) {
				by[k] = append(by[k], m.UploadID)
			}
		}
	}
	trees := []string{manifest.UploadsPrefix(prefix)}
	var out []prunedObject
	for _, k := range plan.PrunableObjectKeys() {
		at := placeKey(roots, trees, k) // #2735: as delete places it (containedKeys)
		if at.own {
			continue
		}
		o := prunedObject{key: k, by: by[k]}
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

// prunedOutsideJudgment is what judgePrunedOutside found of the objects a
// prune would delete outside the roots of the versions it removes, with
// --allow-outside-objects: none of them refuses the prune then.
type prunedOutsideJudgment struct {
	// taken are those in no upload's root, which the flag deletes with the
	// versions.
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
func judgePrunedOutside(ctx context.Context, client *s3.Client, bucket, prefix, datasetID, changed string,
	plan *manifest.PrunePlan, all []*manifest.Manifest, allowOutside bool) (prunedOutsideJudgment, error) {
	var j prunedOutsideJudgment
	outside := prunedOutside(prefix, plan)
	if len(outside) == 0 {
		return j, nil
	}
	var keys []string
	for _, o := range outside {
		keys = append(keys, o.key)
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
	// The pruned versions' own roots, in the prefix's uploads/ tree. An
	// object in another spelling of one, as /p/uploads/<id>/ (the #2769
	// review, round 5, finding 1), is another upload's, which no flag
	// deletes.
	var pruned []string
	for _, m := range plan.Prune {
		pruned = append(pruned, uploadRoots(prefix, m.UploadID)...)
	}
	// The #2769 review, round 4, fix 2: the root of an upload other than
	// the pruned versions' that key k is in, which no flag deletes in; ""
	// for none.
	elsewhere := func(k string) string {
		r := uploadRootIn(k)
		if r == "" || len(underRoots([]string{k}, pruned)) > 0 {
			return ""
		}
		return r
	}
	var found []prunedObject
	for _, o := range outside {
		if !free[o.key] {
			continue
		}
		if o.root != "" {
			live, err := rootHoldsManifest(ctx, stored, o)
			if err != nil {
				return j, unable(o.key, "whether an upload's manifest is stored in the root of", err)
			}
			if !live {
				// A compacted ancestor's, in the root of an upload of the
				// prefix that holds no manifest, is deleted with the versions.
				continue
			}
			o.live = true
		}
		_, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(o.key)})
		switch {
		case manifest.IsNotFound(err):
			continue
		case err != nil:
			return j, unable(o.key, "whether S3 stores", err)
		}
		o.stored = []string{o.key}
		// The #2769 review, round 3, finding 3: the roots and trees of one
		// S3 stores, only. A LIST of them that S3 refused refused the prune
		// over a key that holds nothing, which v0.54.0 never did.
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
			// whose version a prune compacted, which nothing here tells
			// apart, so no flag deletes it.
			// Rounds 1 to 3 asked whether another root of its tree holds a
			// manifest, with a LIST of each spelling of each tree: each round
			// found another the flag deleted, and a LIST S3 refused refused a
			// prune v0.54.0 ran.
			if held == "" {
				o.inRoot = elsewhere(o.key)
			}
		}
		found = append(found, o)
	}
	// The #2769 review, round 7, finding 3: refused only where the flag
	// would take something. An object only ever kept, another upload's
	// (prunedObject.another), is listed as Not deleted, and the prune goes
	// on, flag or not.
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

// leave returns keys, what a prune deletes, less j.kept.
func (j prunedOutsideJudgment) leave(keys []string) []string {
	if len(j.kept) == 0 {
		return keys
	}
	drop := map[string]bool{}
	for _, o := range j.kept {
		drop[o.key] = true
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
			_, _ = fmt.Fprintf(w, "     - %s\n", termsafe.LineFor(w, l)) // #2879: a row each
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
		_, _ = fmt.Fprintf(w, "  Not deleted%s: %d object(s) the pruned versions' manifests name %s, which prune never "+
			"deletes, flag or not (#2662). A version that names another upload's objects may have been planted by "+
			"anyone who may write under the prefix: check who wrote the versions that name one before you remove "+
			"it by hand:\n", since, n, in)
		list(j.kept)
	}
}

// warnKept says on w, stderr, what print lists as Not deleted, j.kept, in
// bucket, as a warning: a version that names another upload's objects may
// have been planted, and the prune exits 0 (#2795). The listing is on
// stdout, so a scheduled prune --force that checks its exit code, and
// mails its stderr, never saw it. since is print's. It names the first
// object, and is written so it can't act on the terminal (terminalSafe):
// the keys are what a manifest names.
func (j prunedOutsideJudgment) warnKept(w io.Writer, bucket, since string) {
	n := storedCount(j.kept)
	if n == 0 {
		return
	}
	first := storedLines(bucket, j.kept)[0]
	_, _ = fmt.Fprintln(w, terminalSafe(fmt.Sprintf("Warning: dataset prune: %d object(s) the pruned versions' "+
		"manifests name in another upload's root, or its manifest, were not deleted%s, the first %s. A version that "+
		"names another upload's objects may have been planted by anyone who may write under the prefix: check who "+
		"wrote the versions that name one (Not deleted, on stdout).", n, since, first)))
}

// storedCount is how many of objs S3 stores (prunedObject.stored).
func storedCount(objs []prunedObject) int {
	n := 0
	for _, o := range objs {
		n += len(o.stored)
	}
	return n
}

// storedLines says, for each object of objs S3 stores, in bucket, which
// pruned version names it.
func storedLines(bucket string, objs []prunedObject) []string {
	var out []string
	for _, o := range objs {
		for _, k := range o.stored {
			// The #2769 review: where one in an upload root that holds no
			// manifest is, and how to remove it (round 7, finding 2).
			where := ""
			if o.inRoot != "" {
				where = ": " + keptWhere(bucket, o.inRoot)
			}
			out = append(out, fmt.Sprintf("s3://%s/%s (named by version %s)%s", bucket, k, strings.Join(o.by, ", "),
				where))
		}
	}
	return out
}

// rootHoldsManifest reports whether an upload's manifest, final or partial,
// is stored in a root o is in, o.root's among them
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
		"versions it removes store their objects in, at keys their manifests name, which no other manifest here names "+
		"(https://github.com/scttfrdmn/cargoship/issues/2662). CargoShip has stored every upload's objects in its own "+
		"%s<id>/ since v0.31.0, and a version a prune compacted names its pruned ancestors' in theirs, which hold no "+
		"manifest; a manifest planted under the prefix by anyone who may write there can name any object of the "+
		"bucket. Find out who wrote those manifests before you change anything. Once you have checked that the "+
		"manifests are genuine, --allow-outside-objects deletes those in no upload's root with the versions. Prune deletes no other "+
		"upload's, in the root of an upload whose manifest is stored there, at any depth under the prefix, or its "+
		"manifest, and refuses no prune over one: it leaves those in place, flag or not, and lists them as Not "+
		"deleted, in a dry run too. Nor does it delete one in any other upload root, in any spelling and at any "+
		"depth, outside this prefix's: it may be the data of a dataset at a prefix above this one, whose version a "+
		"prune compacted. It leaves it in place and lists it as Not deleted, with its root: check who wrote the "+
		"versions that name it before you remove it by hand. Any key with uploads/<segment>/ in it, "+
		"whatever the segment, is in such a root, as a direct upload's file under a source directory named "+
		"uploads is (<prefix>/web/uploads/logo/x.png)", datasetID, changed, storedCount(refused),
		manifest.UploadsPrefix(prefix))
	b.WriteString(":")
	const where = "in no upload's root"
	n := 0
	for _, o := range refused {
		for _, k := range o.stored {
			if n++; n == 11 {
				fmt.Fprintf(&b, "\n  ... and %d more", storedCount(refused)-10)
				return errors.New(b.String())
			}
			fmt.Fprintf(&b, "\n  - s3://%s/%s, named by version %s: %s", bucket, k, strings.Join(o.by, ", "), where)
		}
	}
	return errors.New(b.String())
}

// keptWhere says where an object kept in root, an upload root outside the
// prefix's own trees (prunedObject.inRoot), is, in bucket, which no flag
// deletes (the #2769 review, round 4). It gives no command that deletes it,
// nor says the root holds no manifest (round 8, finding 1): a root that
// holds none may still hold a dataset's data, which a version a prune
// compacted reads there, while the versions that name it may have been
// planted to have it listed.
func keptWhere(bucket, root string) string {
	const check = "check who wrote the versions that name it before you remove it"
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
