package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// allowOutsideTagFlagHelp is the help of tag-existing's
// --allow-outside-objects (#2770), as prune's flag of that name says it.
const allowOutsideTagFlagHelp = "Also tag the objects the manifests name that tag-existing otherwise keeps untagged: " +
	"those in no upload's root; those in a root of the prefix's uploads/ that holds no manifest, as the pruned " +
	"ancestors' chunks of a version a prune compacted; and those in a root S3 denies CargoShip a listing of, as S3 " +
	"does where your s3:ListBucket doesn't reach, which with the flag reads as holding no manifest, unless another " +
	"spelling of that root holds one. Check the manifests are genuine first, as a planted one can name any object of " +
	"the bucket, and claim a compaction: with the flag you also vouch that nothing is storing to the prefix, as an " +
	"upload still storing has saved no manifest in its root yet, so don't pass it while a fleet writer stores there. " +
	"No flag tags an object in the root of an upload in another dataset's uploads/ tree, nested in the prefix, beside " +
	"it or its parent's, nor one in a root that holds another upload's manifest"

// locatedObject is where a data object's tags were read: at its key, with
// its tags there, or why none could be read.
type locatedObject struct {
	tags *s3.GetObjectTaggingOutput
	err  error
}

// locateDataObject reads o's tags at its key, the one key it is read at
// (#3168).
func locateDataObject(ctx context.Context, api objectTaggingAPI, bucket string, o dataObject) locatedObject {
	tags, err := api.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String(bucket), Key: aws.String(o.key)})
	return locatedObject{tags: tags, err: err}
}

// keptObject is a data object the manifests name that tag-existing leaves
// untagged, as it may not be the naming upload's (#2770), and why. The
// #2777 review, round 2: tagging is idempotent, unlike a prune's deletes, so
// each object is judged on its own, the rest are tagged, and the run exits
// 1 when it keeps any.
type keptObject struct {
	// Key is the key the manifests name, where S3 stores it.
	Key string `json:"key"`
	// NamedBy are the uploads whose manifests name it.
	NamedBy []string `json:"named_by"`
	// Reason says why it isn't tagged.
	Reason string `json:"reason"`
	// AllowOutsideTags is whether --allow-outside-objects tags it: in no
	// upload's root, or in a root of the prefix's own that holds no
	// manifest (the #2777 review, round 3), or that S3 denied listing
	// (round 6, finding 2). No flag tags the rest.
	AllowOutsideTags bool `json:"allow_outside_tags,omitempty"`
	// AlreadyTagged is whether it carried the tag when it was judged, which
	// tag-existing never removes (the #2777 review, round 2, finding 4).
	AlreadyTagged bool `json:"already_tagged,omitempty"`
	// Unjudged is whether a read judging it needed failed with an error
	// other than a denial or a not-found, such as a throttle or a 5xx
	// (unjudged): no flag tags it, and it fails the run (#2864).
	Unjudged bool `json:"unjudged,omitempty"`
	// manifestless is whether it is kept as in a root of the prefix's own
	// that holds no manifest (tagManifestlessWithFlag), and denied whether
	// as in a root S3 denied listing (tagDeniedWithFlag).
	manifestless, denied bool
}

// tagVerdict is what tag-existing does with a data object, by the key S3
// stores it at (judgeTaggedOutside, the #2777 review, round 3).
type tagVerdict int

const (
	// tagIt tags it: in the roots of an upload whose manifest names it.
	tagIt tagVerdict = iota
	// tagOutsideWithFlag tags it only with --allow-outside-objects: in no
	// upload's root.
	tagOutsideWithFlag
	// tagManifestlessWithFlag tags it only with --allow-outside-objects: in
	// a root of the prefix's own that holds no manifest, a compaction
	// recorded or not (the #2777 review, round 4, finding 2).
	tagManifestlessWithFlag
	// tagDeniedWithFlag tags it only with --allow-outside-objects: in a
	// root S3 denied listing (round 6, finding 2), as it does where the
	// caller's s3:ListBucket doesn't reach.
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
// store their objects in, by upload ID: each one's uploads/<id>/ there
// (uploadRoots). trees are the prefix's own uploads/ trees: its uploads/
// (#3167).
//
// The #2777 review, round 3: no tree with a leading "/" is the prefix's
// own (#2769 review, round 5, finding 1). An object in such a root is in
// an upload root of another tree, which no flag tags.
func taggedRoots(prefix string, manifests []*manifest.Manifest) (roots map[string][]string, trees []string) {
	roots = map[string][]string{}
	for _, m := range manifests {
		for _, r := range uploadRoots(prefix, m.UploadID) {
			if !slices.Contains(roots[m.UploadID], r) {
				roots[m.UploadID] = append(roots[m.UploadID], r)
			}
		}
	}
	return roots, []string{manifest.UploadsPrefix(prefix)}
}

// inNamingRoots reports whether key, o's key, is in the roots of an upload
// whose manifest names o (dataObject.by, taggedRoots). #2777 review, 2: in
// any upload's root here was inside, so a version planted as u2 had an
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
	// roots and trees are taggedRoots's.
	roots map[string][]string
	trees []string
	// unreadable are the uploads here whose manifests can't be read.
	unreadable map[string]bool
}

// judgeTaggedOutside judges, before anything is tagged, the data objects
// tag-existing would tag outside the roots of the uploads whose manifests,
// read under prefix, name them (taggedRoots, inNamingRoots, #2770). A
// manifest's keys are whatever its writer wrote, and one planted under the
// prefix by anyone who may PutObject there named any object of the bucket:
// tag-existing tagged it, and a lifecycle rule that selects the tag
// transitioned or expired it.
//
// Each object with its key outside those roots is located first, where
// tagDataObject then tags it (dataObject.located), and judged at its key
// (judge). One stored inside them is tagged as before. One that already
// carries the tag is judged as any other (the #2777 review, round 2, finding
// 4): one skipped unjudged was tagged once its tag was removed, or the
// object overwritten, before the tagging pass, which reads its tags again;
// already tagged means only that no PUT is needed (putChunkTag). Each other
// is kept (dataObject.kept), and the rest are tagged: the #2777 review,
// round 2, as a refusal of the whole run had one unreadable manifest, or one
// planted, keep every other upload's objects untagged. allowOutside tags
// those only it tags instead, returned as outside (tagOutsideWithFlag,
// tagManifestlessWithFlag, tagDeniedWithFlag); it changes nothing else.
func judgeTaggedOutside(ctx context.Context, api objectTaggingAPI, bucket, prefix string, manifests []*manifest.Manifest,
	unreadable []unreadableManifest, objects []dataObject, allowOutside bool) (judged []dataObject, outside []string) {
	roots, trees := taggedRoots(prefix, manifests)
	var idx []int
	for i, o := range objects {
		if !inNamingRoots(roots, o, o.key) {
			idx = append(idx, i)
		}
	}
	judged = slices.Clone(objects)
	if len(idx) == 0 {
		return judged, nil
	}
	j := &tagJudge{api: api, stored: manifest.NewStoredUploads(api, bucket), bucket: bucket, prefix: prefix, roots: roots,
		trees: trees, unreadable: map[string]bool{}}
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
				if kept[n] = j.judge(ctx, *o); kept[n] != nil && hasChunkTag(l.tags.TagSet) {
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
			outside = append(outside, k.Key)
		default:
			judged[i].kept = k
		}
	}
	slices.Sort(outside)
	return judged, outside
}

// judge judges o at its key, where S3 stores it (judgeKey): nil when it is
// tagged, else why it is kept. No tree is listed: what a tree's other roots
// hold decides nothing.
func (j *tagJudge) judge(ctx context.Context, o dataObject) *keptObject {
	verdict, reason := j.judgeKey(ctx, o, o.key)
	if verdict == tagIt {
		return nil
	}
	return &keptObject{Key: o.key, NamedBy: o.by, Reason: reason, AllowOutsideTags: verdict < neverTag,
		Unjudged: verdict == unjudged, manifestless: verdict == tagManifestlessWithFlag,
		denied: verdict == tagDeniedWithFlag}
}

// judgeKey judges key, the key S3 stores o at (the #2777 review, round 3),
// with no LIST of any tree:
//
//   - in the roots of an upload whose manifest names o (taggedRoots), it is
//     tagged;
//   - in an upload's root in a tree of the prefix's own (judgeOwnRoot), it
//     is kept as another upload's, or tagged only with the flag;
//   - in an upload's root, in any spelling of key (keySpellings), of any
//     other tree, a dataset's nested in the prefix, beside it or its
//     parent's, or one with a leading "/", it is never tagged: it may be
//     that upload's, and S3 may deny listing that tree's other roots;
//   - in no upload's root, only the flag tags it.
func (j *tagJudge) judgeKey(ctx context.Context, o dataObject, key string) (tagVerdict, string) {
	if inNamingRoots(j.roots, o, key) {
		return tagIt, ""
	}
	if id, root, name, ok := treeRootOf(j.trees, key); ok {
		return j.judgeOwnRoot(ctx, key, id, root, name)
	}
	for _, k := range keySpellings(key) {
		if root, ok := taggedUploadRootIn(k); ok {
			where := "one nested in the prefix, beside it, or its parent's"
			if strings.HasPrefix(root, "/") {
				where = "one with a leading \"/\", which no release since v0.58.0 writes (#3167)"
			}
			return neverTag, fmt.Sprintf("it is in s3://%s/%s, the root of an upload in another dataset's uploads/ tree "+
				"(%s): it may be that upload's. No flag tags it, so it isn't transitioned, and is billed at its "+
				"storage class until it is removed, or tagged by hand once checked", j.bucket, root, where)
		}
	}
	return tagOutsideWithFlag, "it is in no upload's root, outside the roots of the uploads that name it"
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
	held, err := j.holding(ctx, keySpellings(key))
	switch {
	case manifest.IsAccessDenied(err):
		// The #2777 review, round 6, finding 2: a denial is tagged only with
		// the flag.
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
// slashes, and with one, "/<key>", which no release since v0.58.0 writes
// but a bucket may hold (#3167).
func keySpellings(key string) []string {
	out := []string{key}
	add := func(k string) {
		if k != "" && !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	bare := strings.TrimLeft(key, "/")
	add(bare)
	add("/" + bare)
	return out
}

// holding returns the root of an upload whose manifest is stored there, at
// any depth, that a spelling of a key is in (manifest.UploadRootsOf), "" for
// none.
//
// The #2777 review, round 7, finding 2: it returned at the first root whose
// LIST failed, as manifest.StoredUploads.Holding does, so S3 denying the
// LIST of one spelling's root read as a denial, which the flag tags,
// before the root of another spelling, which may hold another dataset's
// manifest, was listed. Every root is listed now: one that holds a
// manifest is returned, whatever else failed; then a failure other than a
// denial; then a denial.
func (j *tagJudge) holding(ctx context.Context, spellings []string) (string, error) {
	var failed, denied error
	seen := map[string]bool{}
	for _, k := range spellings {
		for _, root := range manifest.UploadRootsOf(k) {
			if seen[root] {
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
		len(kept), bucket, prefix, "s3://"+bucket+"/"+first.Key, first.Reason, lifecycle.ChunkTagging, plantedVersions)
	outside, manifestless, denied, unjudgedN, already := 0, 0, 0, 0, 0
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
		}
	}
	if flagged := outside + manifestless + denied; flagged > 0 {
		fmt.Fprintf(&b, ". Once you have checked that the manifests are genuine, --allow-outside-objects tags %d of them",
			flagged)
		sep := ": "
		if outside > 0 {
			fmt.Fprintf(&b, "%s%d in no upload's root (CargoShip stores every upload's objects in its own %s<id>/)",
				sep, outside, manifest.UploadsPrefix(prefix))
			sep = "; "
		}
		if manifestless > 0 {
			fmt.Fprintf(&b, "%s%d in a root of the prefix's own that holds no "+
				"manifest, as an upload still storing, or one interrupted that a resume may yet complete, has saved "+
				"none in its root yet, and a version a prune compacted names its pruned ancestors' objects in theirs, "+
				"which a manifest planted under the prefix can claim. With the flag you vouch that nothing is "+
				"storing to the prefix: don't pass it while a fleet writer stores to the prefix", sep, manifestless)
			sep = "; "
		}
		if denied > 0 {
			fmt.Fprintf(&b, "%s%d in a root S3 denied CargoShip a listing of, as S3 does where your s3:ListBucket "+
				"doesn't reach. With the flag you vouch for what it couldn't read: that no other upload's manifest is "+
				"stored in that root and nothing is storing to it", sep, denied)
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
// #2864: and one a read judging it needed failed for (keptObject.Unjudged),
// a throttle or a 5xx, fails the run, whatever the flags, already tagged or
// not, as tagDataObject failed it before v0.55.0.
func keptFails(k keptObject) bool {
	return k.Unjudged || k.AllowOutsideTags && !k.AlreadyTagged
}

// keptLine is how the report names k, kept untagged in bucket.
func keptLine(bucket string, k keptObject) string {
	return fmt.Sprintf("s3://%s/%s, named by upload %s: %s", bucket, k.Key, strings.Join(k.NamedBy, ", "), k.Reason)
}
