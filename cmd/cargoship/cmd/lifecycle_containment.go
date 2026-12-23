package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// allowOutsideTagFlagHelp is the help of tag-existing's
// --allow-outside-objects (#2770), as prune's flag of that name says it.
const allowOutsideTagFlagHelp = "Also tag the objects the manifests name that tag-existing otherwise keeps untagged: " +
	"those in no upload's root, at their keys or at the keys a release before #1637 read their chunks at, as the " +
	"files of a direct upload before v0.31.0, at PREFIX/<path>, and the chunks a balance --execute from v0.42.0 to " +
	"v0.51.1 made in a bucket named \"uploads\"; those in a root of the prefix's uploads/, or a naming upload's " +
	"rooted root (/PREFIX/uploads/<id>/) or its root under the prefix with its // or . or .. collapsed, that holds " +
	"no manifest, as the pruned ancestors' chunks of a version a prune compacted, the files a resume before v0.52.0 " +
	"stored rooted, and the files a direct upload before v0.52.0 stored, and the copies a resume kept of them, under " +
	"the prefix collapsed; and those S3 denies CargoShip what it needs to " +
	"judge them, the tags at another key of them or a listing of a root they are in, as S3 does where your " +
	"s3:ListBucket doesn't reach, which with the flag read as not stored and as holding no manifest, unless " +
	"another spelling of that root holds one. Check the manifests are genuine first, as a planted one can name any object of the " +
	"bucket, and claim a compaction: with the flag you also vouch that nothing is storing to the prefix, or to it " +
	"collapsed, as an upload still storing has saved no manifest in its root yet, so don't pass it while a fleet " +
	"writer stores there. No flag tags an object in the root of an upload in another dataset's uploads/ tree, nested in the " +
	"prefix, beside it, its parent's or rooted (/PREFIX/uploads/), nor one in a root that holds another upload's " +
	"manifest"

// locatedObject is where a data object's tags were read (manifest.ReadAtAlternates):
// the key that holds it and its tags there, or why none could be read.
type locatedObject struct {
	tags *s3.GetObjectTaggingOutput
	at   string
	err  error
}

// locateDataObject reads o's tags at its key or, when it misses there, at
// the first of its other keys that holds it, as restore reads it (#1637).
func locateDataObject(ctx context.Context, api objectTaggingAPI, bucket string, o dataObject) locatedObject {
	tags, at, err := manifest.ReadAtAlternates(o.key, o.alts, func(k string) (*s3.GetObjectTaggingOutput, error) {
		return api.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String(bucket), Key: aws.String(k)})
	})
	return locatedObject{tags: tags, at: at, err: err}
}

// keptObject is a data object the manifests name that tag-existing leaves
// untagged, as it may not be the naming upload's (#2770), and why. The
// #2777 review, round 2: tagging is idempotent, unlike a prune's deletes, so
// each object is judged on its own, the rest are tagged, and the run exits
// 1 when it keeps any.
type keptObject struct {
	// Key is the key the manifests name, and StoredAt where S3 stores it
	// when that is another key (its prior key, its pre-#1012 twin, #1637).
	Key      string `json:"key"`
	StoredAt string `json:"stored_at,omitempty"`
	// NamedBy are the uploads whose manifests name it.
	NamedBy []string `json:"named_by"`
	// Reason says why it isn't tagged.
	Reason string `json:"reason"`
	// AllowOutsideTags is whether --allow-outside-objects tags it: in no
	// upload's root, or in a root of the prefix's own that holds no
	// manifest (the #2777 review, round 3), or with another key whose tags
	// S3 denied reading (round 5, finding 1). No flag tags the rest.
	AllowOutsideTags bool `json:"allow_outside_tags,omitempty"`
	// AlreadyTagged is whether it carried the tag when it was judged, which
	// tag-existing never removes (the #2777 review, round 2, finding 4).
	AlreadyTagged bool `json:"already_tagged,omitempty"`
	// Unjudged is whether a read judging it needed failed with an error
	// other than a denial or a not-found, such as a throttle or a 5xx
	// (unjudged): no flag tags it, and it fails the run (#2864).
	Unjudged bool `json:"unjudged,omitempty"`
	// prior is whether StoredAt is its prior key, and copied whether Key is
	// the copy a resume kept under the prefix as path.Join cleaned it of a
	// file the uploads name (#2126). manifestless is whether it is kept as
	// in a root of the prefix's own that holds no manifest
	// (tagManifestlessWithFlag), and denied whether as at another key whose
	// tags S3 denied reading (tagDeniedWithFlag). vouch is whether S3 denied
	// what judging it by any of its keys needs, whether or not that decided
	// it, which the flag vouches for (dataObject.vouched, round 10, finding
	// 1). quiet is whether it fails nothing, flag or not: it is a resume's
	// copy, and S3 denied listing its root under the prefix cleaned
	// (tagCleanedDeniedWithFlag, round 9, finding 1, and round 10, finding
	// 2).
	prior, copied, manifestless, denied, vouch, quiet bool
}

// at returns where S3 stores k's object.
func (k keptObject) at() string {
	if k.StoredAt != "" {
		return k.StoredAt
	}
	return k.Key
}

// tagVerdict is what tag-existing does with a data object, by each key S3
// stores it at, the worst of which decides it (judgeTaggedOutside, the #2777
// review, round 3).
type tagVerdict int

const (
	// tagIt tags it: in the roots of an upload whose manifest names it.
	tagIt tagVerdict = iota
	// tagCleanedDeniedWithFlag tags it only with --allow-outside-objects:
	// in the naming upload's root under the prefix cleaned, which S3 denied
	// listing (judgeCleanedRoot, the #2777 review, round 9, finding 1), as
	// it does a role whose s3:ListBucket reaches the prefix as typed alone.
	// Without the flag a resume's copy there fails nothing, as before
	// v0.55.0 it was said and left untagged, and the run exited 0
	// (storedCopies), for exactly that role; a direct file there fails the
	// run, as tagDataObject's denied Holding failed it (round 10, finding
	// 2). Any other verdict a flag decides outranks it, and fails the run.
	tagCleanedDeniedWithFlag
	// tagOutsideWithFlag tags it only with --allow-outside-objects: in no
	// upload's root.
	tagOutsideWithFlag
	// tagManifestlessWithFlag tags it only with --allow-outside-objects: in
	// a root of the prefix's own that holds no manifest, a compaction
	// recorded or not (the #2777 review, round 4, finding 2).
	tagManifestlessWithFlag
	// tagDeniedWithFlag tags it only with --allow-outside-objects: with
	// another key whose tags S3 denied reading, which may store it there
	// (round 4, finding 3), or not, as S3 denies a read of a missing key
	// where the caller's s3:ListBucket doesn't reach (round 5, finding 1);
	// or in a root S3 denied listing (round 6, finding 2).
	tagDeniedWithFlag
	// neverTag tags it with no flag.
	neverTag
	// unjudged tags it with no flag either, and fails the run, whatever the
	// flags: a read judging it needed failed with an error other than a
	// denial or a not-found, such as a throttle (503 SlowDown) or a 5xx
	// (#2864). It was neverTag, which fails nothing, as no flag changes what
	// is done with another upload's object (keptFails), so a throttled run
	// exited 0, and a job that checks its exit code took it for done, with
	// the object never transitioned. v0.54.0's tagDataObject returned such
	// an error, and the run exited 1.
	unjudged
)

// unjudgedReason is the reason of a kept object a read judging it needed
// failed for (unjudged), what failed said by failed.
func unjudgedReason(failed string) string {
	return failed + ". It is left untagged, and fails the run, whatever the flags: run tag-existing again once S3 " +
		"answers (#2864)"
}

// taggedRoots returns the roots the uploads of manifests, read under prefix,
// store their objects in, by upload ID: each one's uploads/<id>/, in either
// form (uploadRoots). cleaned are their roots under the prefix as path.Join
// cleaned it, where a direct upload before #2052 stored its files and a
// resume kept their copies (cleanedUploadRoot, #2777 review, 1), which a
// direct upload to the prefix so cleaned shares: a key in one is judged as
// in a root of the prefix's own (judgeCleanedRoot, round 7, finding 1).
// rooted are the rooted spellings of both, "/<root>", where a release
// before v0.44.0 stored the uploads of s3://b//p (#2132), and, for one that
// records a rooted prefix "/p" and is read from p, its rooted roots, where
// its keys resolve (manifest.RootedUploadRoots, #2143): a key in one is the
// naming upload's only while no manifest is stored there (judgeKey). trees
// are the prefix's own uploads/ trees, manifest.UploadsPrefixes.
//
// The #2777 review, round 3: no rooted tree is the prefix's own, neither
// manifest.RootedUploadsPrefixes nor that of a manifest that records a
// rooted prefix, as #2773 takes none (#2769 review, round 5, finding 1). A
// version planted under the prefix recording "/p" had a manifest-less root
// of /p/uploads/ judged as the prefix's, so a genuine upload's chunk that a
// release before v0.44.0 stored there was tagged as a pruned ancestor's
// with a compaction the plant claims, or with the flag. An object in such a
// root is in an upload root of another tree now, which no flag tags.
func taggedRoots(prefix string, manifests []*manifest.Manifest) (roots, rooted, cleaned map[string][]string,
	trees []string) {
	roots, rooted, cleaned = map[string][]string{}, map[string][]string{}, map[string][]string{}
	add := func(to []string, rs ...string) []string {
		for _, r := range rs {
			if !slices.Contains(to, r) {
				to = append(to, r)
			}
		}
		return to
	}
	for _, m := range manifests {
		own := uploadRoots(prefix, m.UploadID)
		var ownRooted []string
		if manifest.IsRootedPrefix(m.Prefix) && manifest.NormalizePrefix(m.Prefix) == manifest.NormalizePrefix(prefix) {
			ownRooted = manifest.RootedUploadRoots(m)
		}
		roots[m.UploadID] = add(roots[m.UploadID], own...)
		spelled := slices.Clone(own)
		if c := cleanedUploadRoot(prefix, m.UploadID); c != "" && !slices.Contains(own, c) {
			cleaned[m.UploadID] = add(cleaned[m.UploadID], c)
			spelled = append(spelled, c)
		}
		for _, r := range spelled {
			ownRooted = append(ownRooted, "/"+strings.TrimLeft(r, "/"))
		}
		for _, r := range ownRooted {
			if !slices.Contains(spelled, r) {
				rooted[m.UploadID] = add(rooted[m.UploadID], r)
			}
		}
	}
	return roots, rooted, cleaned, manifest.UploadsPrefixes(prefix)
}

// inNamingRoots reports whether key, a key of o, is in the roots of an
// upload whose manifest names o (dataObject.by, taggedRoots). #2777 review,
// 2: in any upload's root here was inside, so a version planted as u2 had an
// object in u1's root that u1's manifest doesn't name tagged, one a planter
// stored there. An incremental chain's chunk in an earlier version's root is
// named by that version too.
func inNamingRoots(roots map[string][]string, o dataObject, key string) bool {
	return slices.ContainsFunc(o.by, func(id string) bool { return len(underRoots([]string{key}, roots[id])) > 0 })
}

// tagJudge is what judgeTaggedOutside judges each object by, shared by its
// workers.
type tagJudge struct {
	api            objectTaggingAPI
	stored         *manifest.StoredUploads
	bucket, prefix string
	// roots, rooted, cleaned and trees are taggedRoots's.
	roots, rooted, cleaned map[string][]string
	trees                  []string
	// unreadable are the uploads here whose manifests can't be read.
	unreadable map[string]bool
}

// judgeTaggedOutside judges, before anything is tagged, the data objects
// tag-existing would tag outside the roots of the uploads whose manifests,
// read under prefix, name them (taggedRoots, inNamingRoots, #2770). A
// manifest's keys are whatever its writer wrote, and one planted under the
// prefix by anyone who may PutObject there named any object of the bucket,
// directly or by the key a release before #1637 read a chunk at, which the
// prefix and bucket it records place: tag-existing tagged it, and a
// lifecycle rule that selects the tag transitioned or expired it.
//
// Each object with a key outside those roots is located first, where
// tagDataObject then tags it
// (dataObject.located), and judged by every key S3 stores it at (judge), the
// worst deciding. One stored only inside them is tagged as before. One that
// already carries the tag is judged as any other (the #2777 review, round 2,
// finding 4): one skipped unjudged was tagged once its tag was removed, or
// the object overwritten, before the tagging pass, which reads its tags
// again; already tagged means only that no PUT is needed (putChunkTag).
// Each other is kept (dataObject.kept), and the rest are tagged: the #2777
// review, round 2, as a refusal of the whole run had one unreadable
// manifest, or one planted, keep every other upload's objects untagged.
// allowOutside tags those only it tags instead, returned as
// outside (tagOutsideWithFlag, tagManifestlessWithFlag); it changes nothing
// else.
//
// #2777 review, 1: so is a direct file a release before #2052 stored in the
// prefix as path.Join cleaned it, and a copy of one a resume kept there
// (dataObject.copyRoot), which only Holding guarded, so a version planted
// under x//y had another upload's copy, in x/y/uploads/<its id>/, tagged
// with no flag. Round 7, finding 1: in the naming upload's own root there,
// they are judged too (judgeCleanedRoot), as tagDataObject's and
// storedCopies's Holding pass while that root holds no manifest. One shaped
// like an upload's own object, and a compacted version's file of an upload
// a prune merged into it (o.own, o.root), are never tagged, whatever the
// flags (tagDataObject), nor is a copy in an upload root below the upload's
// own there (o.nested, storedCopies), which none of them judges.
func judgeTaggedOutside(ctx context.Context, api objectTaggingAPI, bucket, prefix string, manifests []*manifest.Manifest,
	unreadable []unreadableManifest, objects []dataObject, allowOutside bool) (judged []dataObject, outside []string) {
	roots, rooted, cleaned, trees := taggedRoots(prefix, manifests)
	var idx []int
	for i, o := range objects {
		if o.own || o.root || o.nested {
			continue
		}
		in := func(k string) bool { return inNamingRoots(roots, o, k) }
		if !in(o.key) || slices.ContainsFunc(o.alts, func(k string) bool { return !in(k) }) {
			idx = append(idx, i)
		}
	}
	judged = slices.Clone(objects)
	if len(idx) == 0 {
		return judged, nil
	}
	j := &tagJudge{api: api, stored: manifest.NewStoredUploads(api, bucket), bucket: bucket, prefix: prefix, roots: roots,
		rooted: rooted, cleaned: cleaned, trees: trees, unreadable: map[string]bool{}}
	for _, u := range unreadable {
		j.unreadable[u.UploadID] = true
	}
	kept := make([]*keptObject, len(idx))
	work := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < tagExistingWorkers && w < len(idx); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range work {
				o := &judged[idx[n]]
				l := locateDataObject(ctx, api, bucket, *o)
				o.located = &l
				if l.err != nil {
					continue
				}
				if kept[n] = j.judge(ctx, *o, l.at); kept[n] != nil && hasChunkTag(l.tags.TagSet) {
					kept[n].AlreadyTagged = true
					kept[n].Reason += "; it already carries the tag " + lifecycle.ChunkTagging + ", which tag-existing never removes"
				}
			}
		}()
	}
	for n := range idx {
		work <- n
	}
	close(work)
	wg.Wait()

	for n, i := range idx {
		k := kept[n]
		switch {
		case k == nil:
		case k.AllowOutsideTags && allowOutside:
			outside = append(outside, k.at())
			// Round 9, finding 1: the operator vouches for what S3 denied,
			// at any key (round 10, finding 1).
			judged[i].vouched = k.vouch
		default:
			judged[i].kept = k
		}
	}
	slices.Sort(outside)
	return judged, outside
}

// judge judges o, found at at, by every key S3 stores it at (the #2777
// review, round 3): at, and each of its other keys, its key when it was
// found at another, its pre-#1012 twin, its prior key and its rooted twin,
// outside the roots of the uploads that name it, that a read of its tags
// finds (storedAt). The worst decides (judgeKey): nil when it is tagged,
// else why it is kept. Only at was judged, so a manifest that names an
// object stored in its own root had it tagged though S3 stores it too in
// another dataset's upload root, at another key a manifest names. No tree
// is listed: what a tree's other roots hold decides nothing.
//
// Round 5, finding 2: a direct file's copy that a resume kept is no key of
// the file's. The file is tagged only at its own key, and the copy is
// judged as an object of its own (dataObject.copyRoot), so a file in its
// own root was kept for its copy, and the copy named twice.
func (j *tagJudge) judge(ctx context.Context, o dataObject, at string) *keptObject {
	verdict, reason := j.judgeKey(ctx, o, at)
	// Round 10, finding 1: a denial at any key, decisive or not, is what the
	// flag vouches for (dataObject.vouched).
	denial := func(v tagVerdict) bool { return v == tagDeniedWithFlag || v == tagCleanedDeniedWithFlag }
	vouch := denial(verdict)
	others := slices.Clone(o.alts)
	if at != o.key {
		others = append(others, o.key)
	}
	for _, key := range others {
		if verdict >= neverTag {
			break
		}
		if key == at || inNamingRoots(j.roots, o, key) {
			continue
		}
		v, why := j.storedAt(ctx, o, key)
		vouch = vouch || denial(v)
		if v > verdict {
			verdict, reason = v, why
		}
	}
	if verdict == tagIt {
		return nil
	}
	// Round 10, finding 2: only a resume's copy fails nothing for a denied
	// listing of its root, as before v0.55.0.
	k := &keptObject{Key: o.key, NamedBy: o.by, Reason: reason, AllowOutsideTags: verdict < neverTag,
		Unjudged: verdict == unjudged, prior: o.prior != "" && at == o.prior, copied: o.copyRoot != "", manifestless: verdict == tagManifestlessWithFlag,
		denied: denial(verdict), vouch: vouch, quiet: verdict == tagCleanedDeniedWithFlag && o.copyRoot != ""}
	if at != o.key {
		k.StoredAt = at
	}
	return k
}

// storedAt judges key, another key of o, when S3 stores it there, which a
// read of its tags tells: NotFound alone means it doesn't. Any other failure
// keeps it, with why.
//
// The #2777 review, round 4, finding 3: an AccessDenied was taken as not
// stored, as manifest.ReadAtAlternates takes it from a caller without
// s3:ListBucket, so a policy that grants that but denies
// s3:GetObjectTagging on another dataset's uploads/ hid a key of the object
// stored there, and it was tagged. Such a probe is rare, as an object is
// probed only by its keys outside the naming upload's roots, so erring to
// keeping it costs little.
//
// Round 5, finding 1: S3 denies a read of a missing key too, where the
// caller's s3:ListBucket doesn't reach, as under a role scoped to
// s3:prefix p/* it does each rooted twin, /p/uploads/<id>/…, of an upload
// that records the rooted prefix /p. Kept whatever the flags, every such
// object was kept, and every run exited 1. --allow-outside-objects tags it
// (tagDeniedWithFlag): with it the operator vouches the object isn't stored
// there, and a denied key reads as not stored. A key found stored is judged
// as any other, so one in another tree's root keeps it, flag or not.
//
// Round 6, finding 1: a key whose current version is a delete marker
// (isDeleteMarker) reads as not stored too. It was kept for, flag or not,
// so an object whose prior key or twin was deleted since, as a balance
// deletes the prior key in a versioned bucket, was kept every run.
func (j *tagJudge) storedAt(ctx context.Context, o dataObject, key string) (tagVerdict, string) {
	_, err := j.api.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String(j.bucket), Key: aws.String(key)})
	url := "s3://" + j.bucket + "/" + key
	switch {
	case err == nil:
		v, why := j.judgeKey(ctx, o, key)
		return v, fmt.Sprintf("S3 stores it at another key of it too, %s: %s", url, why)
	case manifest.IsNotFound(err), isDeleteMarker(err):
		return tagIt, ""
	case manifest.IsAccessDenied(err):
		return tagDeniedWithFlag, fmt.Sprintf("can't tell whether it is also stored at %q: S3 denied reading its tags "+
			"there (%v), as it does for a key that doesn't exist where your s3:ListBucket doesn't reach. "+
			"--allow-outside-objects tags it: with it you vouch that it isn't stored there", url, err)
	}
	return unjudged, unjudgedReason(fmt.Sprintf("can't tell whether it is also stored at %q: %v", url, err))
}

// judgeKey judges key, a key S3 stores o at (the #2777 review, round 3),
// with no LIST of any tree:
//
//   - in the roots of an upload whose manifest names o (taggedRoots), it is
//     tagged, and in a rooted spelling of them kept while a manifest is
//     stored in that root, and tagged only with the flag while none is
//     (judgeRootedRoot); in its root under the prefix cleaned, judged as in
//     a root of the prefix's own (judgeCleanedRoot);
//   - in an upload's root in a tree of the prefix's own (judgeOwnRoot), it
//     is kept as another upload's, or tagged only with the flag;
//   - in an upload's root, in any spelling of key (keySpellings), of any
//     other tree, a dataset's nested in the prefix, beside it or its
//     parent's, or a rooted one, it is never tagged. That is another upload's, or a genuine
//     chunk a balance --execute from v0.42.0 to v0.51.1 stored under the
//     prefix "uploads", at uploads/<id>/… (#2769), or a file a direct upload
//     before v0.31.0 stored at such a path: what that tree's other roots
//     hold doesn't tell them apart, and S3 may deny listing them;
//   - in no upload's root, only the flag tags it.
func (j *tagJudge) judgeKey(ctx context.Context, o dataObject, key string) (tagVerdict, string) {
	if inNamingRoots(j.roots, o, key) {
		return tagIt, ""
	}
	for _, id := range o.by {
		for _, r := range j.rooted[id] {
			if strings.HasPrefix(key, r) {
				return j.judgeRootedRoot(ctx, id, r)
			}
		}
	}
	for _, id := range o.by {
		for _, r := range j.cleaned[id] {
			if strings.HasPrefix(key, r) {
				return j.judgeCleanedRoot(ctx, o, key, id, r)
			}
		}
	}
	if id, root, name, ok := treeRootOf(j.trees, key); ok {
		return j.judgeOwnRoot(ctx, key, id, root, name)
	}
	for _, k := range keySpellings(j.prefix, key) {
		if root, ok := taggedUploadRootIn(k); ok {
			where := "one nested in the prefix, beside it, or its parent's"
			if strings.HasPrefix(root, "/") {
				where = "a rooted one, where a release before v0.44.0 stored a dataset at s3://" + j.bucket + "//" +
					strings.TrimLeft(root[:strings.LastIndex(strings.TrimSuffix(root, "/"), "/uploads/")], "/")
			}
			return neverTag, fmt.Sprintf("it is in s3://%s/%s, the root of an upload in another dataset's uploads/ tree "+
				"(%s): it may be that upload's, or a genuine chunk a balance --execute before #1637 stored, or file a "+
				"direct upload before v0.31.0 stored. No flag tags it, so it isn't transitioned, and is billed at its "+
				"storage class until it is removed, or tagged by hand once checked", j.bucket, root, where)
		}
	}
	return tagOutsideWithFlag, "it is in no upload's root, outside the roots of the uploads that name it"
}

// judgeRootedRoot judges a key in root, a rooted root of upload id, whose
// manifest names it (taggedRoots): a release before v0.44.0 stored the
// uploads of s3://b//p, their manifests included, under /p/uploads/<id>/.
// The manifest of id is read from the prefix, not from there, so one stored
// in root is another upload's, such as the genuine upload a version planted
// at its ID recording "/p" names the objects of (the #2777 review, round 3),
// and the key is kept.
//
// Round 6, finding 3: one in a rooted root that holds no manifest was
// tagged with no flag, which judgeOwnRoot tags only with the flag, as an
// interrupted upload's chunks may yet be resumed. An upload a release
// before v0.44.0 stored for s3://b//p, interrupted before it saved a
// manifest, left its chunks in /p/uploads/Z/; a version planted under p
// recording "/p" at ID Z named them, and an expire rule deleted them once
// tagged. It is tagManifestlessWithFlag now.
//
// Round 6, finding 2: a role whose s3:ListBucket is scoped to p/* is denied
// every such LIST, so the key was kept whatever the flags. A denial is
// tagDeniedWithFlag now, as one of a read of tags is (storedAt); any other
// failure keeps it.
func (j *tagJudge) judgeRootedRoot(ctx context.Context, id, root string) (tagVerdict, string) {
	held, err := j.stored.Holds(ctx, root)
	switch {
	case manifest.IsAccessDenied(err):
		return tagDeniedWithFlag, fmt.Sprintf("it is in s3://%s/%s, a rooted root of upload %s, and S3 denied listing it "+
			"(%v), as it does where your s3:ListBucket doesn't reach, so whether a manifest is stored there can't be told. "+
			"%s", j.bucket, root, id, err, deniedListFlag)
	case err != nil:
		return unjudged, unjudgedReason(fmt.Sprintf("it is in s3://%s/%s, a rooted root of upload %s, and whether a "+
			"manifest is stored there can't be told: %v", j.bucket, root, id, err))
	case held:
		return neverTag, fmt.Sprintf("the object there may be another upload's (one is stored at %s): a release before "+
			"v0.44.0 stored an upload's manifest in its rooted root, and the manifest of upload %s that names it is read "+
			"from the prefix, not from there", root, id)
	}
	return tagManifestlessWithFlag, fmt.Sprintf("its rooted root, s3://%s/%s, holds no manifest: it may be the chunk of "+
		"an upload a release before v0.44.0 stored there, interrupted before it saved one, which a resume may yet "+
		"complete, and a manifest planted under the prefix that records the rooted prefix can claim its ID, %s. "+
		"--allow-outside-objects tags it: with it you vouch that nothing is storing to it, or will resume an upload "+
		"there", j.bucket, root, id)
}

// judgeOwnRoot judges key, in root, the uploads/<id>/ of upload id in a tree
// of the prefix's own, as name there, which no manifest that names the
// object owns. One in the root of an upload whose manifest can't be read is
// kept: whether it names the object can't be told (the #2777 review, round
// 2, finding 1). One in a root that holds a manifest, final or partial, in
// any spelling of key (holding), is another upload's. One in a root that
// holds none may be the chunk of an upload still storing, which has saved no
// manifest yet (#1691), or a pruned ancestor's of a version a prune
// compacted, which only the operator can tell apart: --allow-outside-objects
// tags it (round 3), and says the operator vouches that nothing is storing
// to the prefix. Round 4, finding 2: one named by a manifest that records a
// compaction, in it or in the backup beside it, was tagged with no flag
// (finding 2 of round 2), and a planter writes that record, and the backup,
// as it writes the keys: a plant at uploads/u9/ naming the chunks of u7,
// still storing, had them tagged, and an expire rule deleted them.
func (j *tagJudge) judgeOwnRoot(ctx context.Context, key, id, root, name string) (tagVerdict, string) {
	switch {
	case manifest.IsManifestObjectName(name):
		return neverTag, "it is another upload's manifest object"
	case j.unreadable[id]:
		return neverTag, fmt.Sprintf("it is in s3://%s/%s, the root of upload %s here, whose manifest can't be read, so "+
			"whether that upload's manifest names it can't be told", j.bucket, root, id)
	}
	held, err := j.holding(ctx, keySpellings(j.prefix, key))
	switch {
	case manifest.IsAccessDenied(err):
		// The #2777 review, round 6, finding 2, as judgeRootedRoot's.
		return tagDeniedWithFlag, fmt.Sprintf("it is in s3://%s/%s, the root of upload %s here, and S3 denied listing a "+
			"root it is in (%v), as it does where your s3:ListBucket doesn't reach, so whether another upload stores it "+
			"can't be told. %s, so don't pass it while a fleet writer stores to the prefix", j.bucket, root, id, err,
			deniedListFlag)
	case err != nil:
		return unjudged, unjudgedReason(fmt.Sprintf("can't check whether another upload stores it: %v", err))
	case held != "":
		return neverTag, fmt.Sprintf("the object there may be another upload's (one is stored at %s)", held)
	}
	return tagManifestlessWithFlag, fmt.Sprintf("its root, s3://%s/%s, holds no manifest: it may be the chunk of an upload "+
		"still storing, which has saved no manifest yet (#1691), or a pruned ancestor's of a version a prune compacted, "+
		"and a manifest planted under the prefix can claim a compaction as it can claim any key. "+
		"--allow-outside-objects tags it: with it you vouch that nothing is storing to the prefix, so don't pass it "+
		"while a fleet writer stores to the prefix", j.bucket, root)
}

// deniedListFlag is what a kept object's reason says of the flag when S3
// denied listing a root it is in (the #2777 review, round 6, finding 2).
const deniedListFlag = "--allow-outside-objects tags it: with it you vouch that no other upload's manifest is stored " +
	"there, and that nothing is storing to it"

// judgeCleanedRoot judges key, in root, the root of upload id, whose
// manifest names it, under the prefix as path.Join cleaned it,
// x/y/uploads/<id>/ under x//y (cleanedUploadRoot), where a direct upload
// before v0.52.0 stored its files and a resume kept copies of them. It is
// judged as judgeOwnRoot judges a root of the prefix's own: one that holds a
// manifest, in any spelling of key but the roots of the uploads that name o
// (their manifests are read from there), is another upload's, and kept; one
// S3 denies listing is tagged only with the flag; and so is one that holds
// none.
//
// The #2777 review, round 7, finding 1: it was taken as the naming
// upload's own root, unjudged, and only tagDataObject's Holding guarded a
// direct file there (dataObject.cleaned), which passes while the root holds
// no manifest. A direct upload u7 to s3://b/x/y still storing has saved
// none yet; a version planted under x//y at ID u7 named its files, they
// were tagged with no flag, and an expire rule deleted them.
func (j *tagJudge) judgeCleanedRoot(ctx context.Context, o dataObject, key, id, root string) (tagVerdict, string) {
	where := fmt.Sprintf("it is in s3://%s/%s, the root of upload %s under the prefix with its // or . or .. collapsed",
		j.bucket, root, id)
	if manifest.IsManifestObjectName(strings.TrimPrefix(key, root)) {
		return neverTag, "it is another upload's manifest object"
	}
	var naming []string
	for _, by := range o.by {
		naming = append(naming, j.roots[by]...)
	}
	held, err := j.holding(ctx, keySpellings(j.prefix, key), naming...)
	switch {
	case manifest.IsAccessDenied(err):
		// Round 9, finding 1: a copy fails nothing (tagCleanedDeniedWithFlag),
		// and a direct file fails the run, as before v0.55.0 (round 10,
		// finding 2).
		left := "It is left untagged, and fails nothing, as such a copy was before v0.55.0"
		if o.copyRoot == "" {
			left = "It is left untagged, and fails the run, as such a file did before v0.55.0"
		}
		return tagCleanedDeniedWithFlag, fmt.Sprintf("%s, and S3 denied listing a root it is in (%v), as it does a "+
			"role whose s3:ListBucket reaches the prefix as typed alone, so whether another upload stores it can't "+
			"be told. %s. %s", where, err, left, deniedListFlag)
	case err != nil:
		return unjudged, unjudgedReason(fmt.Sprintf("can't check whether another upload stores it: %v", err))
	case held != "":
		return neverTag, fmt.Sprintf("the object there may be another upload's (one is stored at %s)", held)
	}
	return tagManifestlessWithFlag, fmt.Sprintf("%s, which holds no manifest: a direct upload before v0.52.0 stored "+
		"its files there, and a resume kept copies of them, but so does a direct upload to s3://%s/%s still storing, "+
		"which has saved no manifest yet, and a manifest planted under the prefix can claim its ID. "+
		"--allow-outside-objects tags it: with it you vouch that nothing is storing to s3://%s/%s", where, j.bucket,
		manifest.CleanedPrefix(j.prefix), j.bucket, manifest.CleanedPrefix(j.prefix))
}

// taggedUploadRootIn returns the deepest upload root key is in,
// "<base>/uploads/<id>/" (manifest.UploadRootsOf), as prune's uploadRootIn
// does (#2773), under a name of its own until #2735 unifies them.
func taggedUploadRootIn(key string) (string, bool) {
	for _, r := range manifest.UploadRootsOf(key) {
		dir := strings.TrimSuffix(r, "/")
		if strings.HasPrefix(key, r) && manifest.IsUploadIDSegment(dir[strings.LastIndex(dir, "/")+1:]) {
			return r, true
		}
	}
	return "", false
}

// keySpellings returns key and each other spelling of it an upload's root
// may be in (the #2777 review, round 2, finding 3): without its leading
// slashes, and rooted, "/<key>", where a release before v0.44.0 stored the
// uploads of s3://b//p (#2132); as path.Join cleaned it, where a direct
// upload before #2052 stored its files under the prefix with its // or . or
// .. collapsed; and, for a key under the prefix so cleaned, under the prefix
// as typed.
func keySpellings(prefix, key string) []string {
	out := []string{key}
	add := func(k string) {
		if k != "" && !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	bare := strings.TrimLeft(key, "/")
	add(bare)
	add("/" + bare)
	add(strings.TrimPrefix(path.Clean("/"+bare), "/"))
	if c := manifest.CleanedPrefix(prefix); c != "" {
		if rest, ok := strings.CutPrefix(bare, c+"/"); ok {
			add(manifest.NormalizePrefix(prefix) + "/" + rest)
		}
	}
	return out
}

// holding returns the root of an upload whose manifest is stored there, at
// any depth, that a spelling of a key is in (manifest.UploadRootsOf), but
// skip, "" for none.
//
// The #2777 review, round 7, finding 2: it returned at the first root whose
// LIST failed, as manifest.StoredUploads.Holding does, so S3 denying the
// LIST of a rooted spelling's root read as a denial, which the flag tags,
// before the root of another spelling, which may hold another dataset's
// manifest, was listed. Every root is listed now: one that holds a
// manifest is returned, whatever else failed; then a failure other than a
// denial; then a denial.
func (j *tagJudge) holding(ctx context.Context, spellings []string, skip ...string) (string, error) {
	var failed, denied error
	seen := map[string]bool{}
	for _, k := range spellings {
		for _, root := range manifest.UploadRootsOf(k) {
			if seen[root] || slices.Contains(skip, root) {
				continue
			}
			seen[root] = true
			held, err := j.stored.Holds(ctx, root)
			switch {
			case manifest.IsAccessDenied(err):
				if denied == nil {
					denied = err
				}
			case err != nil:
				if failed == nil {
					failed = err
				}
			case held:
				return root, nil
			}
		}
	}
	if failed != nil {
		return "", failed
	}
	return "", denied
}

// isDeleteMarker reports whether err is S3's answer to a read of the tags of
// a key whose current version is a delete marker: 405 MethodNotAllowed, with
// x-amz-delete-marker: true (the #2777 review, round 6, finding 1). Nothing
// else is: any other 405, or a delete marker's header on another status or
// code, isn't.
func isDeleteMarker(err error) bool {
	var re *awshttp.ResponseError
	if !errors.As(err, &re) || re.Response == nil || re.HTTPStatusCode() != http.StatusMethodNotAllowed ||
		re.Response.Header.Get("x-amz-delete-marker") != "true" {
		return false
	}
	var api smithy.APIError
	return errors.As(err, &api) && api.ErrorCode() == "MethodNotAllowed"
}

// hasChunkTag reports whether tags hold the chunk tag (lifecycle.ChunkTagging).
func hasChunkTag(tags []s3types.Tag) bool {
	return slices.ContainsFunc(tags, func(t s3types.Tag) bool {
		return aws.ToString(t.Key) == lifecycle.ChunkTagKey && aws.ToString(t.Value) == lifecycle.ChunkTagValue
	})
}

// keptSummary is what the run's failure says of kept, the objects it kept
// untagged under prefix in bucket (#2770), in key order: how many, the first
// quoted, those --allow-outside-objects tags, with the layouts that stored
// a genuine one there and what the flag vouches for, and those no flag tags
// (the #2777 review, round 3).
func keptSummary(bucket, prefix string, kept []keptObject) string {
	first := kept[0]
	if i := slices.IndexFunc(kept, keptFails); i >= 0 {
		first = kept[i]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d data object(s) the manifests under s3://%s/%s name were kept untagged, as each may not be "+
		"the naming upload's, the first %q: %s (https://github.com/scttfrdmn/cargoship/issues/2770). Tagged, an "+
		"object is transitioned or expired by every lifecycle rule that selects the tag %s, and %s",
		len(kept), bucket, prefix, "s3://"+bucket+"/"+first.at(), first.Reason, lifecycle.ChunkTagging, plantedVersions)
	outside, manifestless, denied, unjudgedN, already, prior := 0, 0, 0, 0, 0, false
	for _, k := range kept {
		if k.AlreadyTagged && !k.Unjudged {
			already++
		}
		switch {
		case k.Unjudged:
			unjudgedN++
		case k.manifestless:
			manifestless++
		case k.denied:
			denied++
		case k.AllowOutsideTags:
			outside++
			prior = prior || k.prior
		}
	}
	if flagged := outside + manifestless + denied; flagged > 0 {
		fmt.Fprintf(&b, ". Once you have checked that the manifests are genuine, --allow-outside-objects tags %d of them",
			flagged)
		sep := ": "
		if outside > 0 {
			fmt.Fprintf(&b, "%s%d in no upload's root (CargoShip has stored every upload's objects in its own %s<id>/ "+
				"since v0.31.0; a direct upload before v0.31.0 stored each file at <prefix>/<path>", sep, outside,
				manifest.UploadsPrefix(prefix))
			// #2769: and the genuine layout of a prior key in no upload's root.
			if prior {
				b.WriteString(", and a balance --execute of a release from v0.42.0 to v0.51.1 in a bucket named " +
					"\"uploads\" stored the chunks it made at the key such a release read them at, #1637")
			}
			b.WriteString(")")
			sep = "; "
		}
		if manifestless > 0 {
			fmt.Fprintf(&b, "%s%d in a root of the prefix's own, or a naming upload's rooted root or its root under the "+
				"prefix with its // or . or .. collapsed, that holds no "+
				"manifest, as an upload still storing, or one interrupted that a resume may yet complete, has saved "+
				"none in its root yet, and a version a prune compacted names its pruned ancestors' objects in theirs, "+
				"which a manifest planted under the prefix can claim. With the flag you vouch that nothing is "+
				"storing to the prefix: don't pass it while a fleet writer stores to the prefix", sep, manifestless)
			sep = "; "
		}
		if denied > 0 {
			fmt.Fprintf(&b, "%s%d that S3 denied CargoShip what it needs to judge them, the tags at another key of "+
				"each, or a listing of a root it is in, as S3 does where your s3:ListBucket doesn't reach, a key that "+
				"doesn't exist included. With the flag you vouch for what it couldn't read: that the object isn't "+
				"stored at that key, or that no other upload's manifest is stored in that root and nothing is storing "+
				"to it", sep, denied)
		}
	}
	// #2864.
	if unjudgedN > 0 {
		fmt.Fprintf(&b, ". %d of them couldn't be judged, as a read judging each needed failed with an error other "+
			"than a denial or a not-found, such as a throttle or a 5xx: no flag tags them, and they fail the run. Run "+
			"tag-existing again once S3 answers", unjudgedN)
	}
	if n := len(kept) - outside - manifestless - denied - unjudgedN; n > 0 {
		fmt.Fprintf(&b, ". No flag tags %d of them, which may be another upload's: each stays untransitioned, billed at "+
			"its storage class until it is removed, or tagged by hand once checked, and fails nothing, as no flag "+
			"changes what is done with it", n)
	}
	if already > 0 {
		fmt.Fprintf(&b, ". %d of them already carry the tag, which tag-existing never removes, and fail nothing", already)
	}
	return b.String()
}

// plantedVersions is what the report and keptSummary say of the manifests
// that name a kept object, as prune says it of the versions that name an
// object it doesn't delete (the #2777 review, round 8).
const plantedVersions = "a version that names another upload's objects may have been planted by anyone who may " +
	"write under the prefix: find out who wrote the manifests that name one before you tag it, or anything else, " +
	"by hand"

// keptFails reports whether k, a kept object, fails the run: whether
// --allow-outside-objects tags it, and it doesn't already carry the tag (the
// #2777 review, round 8). One no flag tags fails nothing, as no flag changes
// what is done with it, as prune refuses only where its flag changes what
// it deletes (#2773); and one already tagged, by hand once checked as the
// reason says, or with the flag, fails nothing, as it would on every run.
// Both are still named.
//
// Round 9, finding 1: nor does a resume's copy in the naming upload's root
// under the prefix cleaned that S3 denied listing (keptObject.quiet), as a
// role scoped to the prefix as typed is denied every such LIST, and such a
// copy failed nothing before v0.55.0. A direct file there still fails the
// run, as it did then (round 10, finding 2).
//
// #2864: and one a read judging it needed failed for (keptObject.Unjudged),
// a throttle or a 5xx, fails the run, whatever the flags, already tagged or
// not, as tagDataObject failed it before v0.55.0.
func keptFails(k keptObject) bool {
	return k.Unjudged || k.AllowOutsideTags && !k.AlreadyTagged && !k.quiet
}

// keptLine is how the report names k, kept untagged in bucket.
func keptLine(bucket string, k keptObject) string {
	by := strings.Join(k.NamedBy, ", ")
	switch {
	case k.copied:
		return fmt.Sprintf("s3://%s/%s, the copy a resume kept, under the prefix with its // or . or .. collapsed, of a "+
			"file upload %s names: %s", bucket, k.at(), by, k.Reason)
	case k.prior:
		return fmt.Sprintf("s3://%s/%s, the key a release before #1637 read s3://%s/%s at, which upload %s names: %s",
			bucket, k.at(), bucket, k.Key, by, k.Reason)
	case k.StoredAt != "":
		return fmt.Sprintf("s3://%s/%s, another key of s3://%s/%s, which upload %s names: %s", bucket, k.at(), bucket,
			k.Key, by, k.Reason)
	}
	return fmt.Sprintf("s3://%s/%s, named by upload %s: %s", bucket, k.Key, by, k.Reason)
}
