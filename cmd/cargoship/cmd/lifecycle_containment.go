package cmd

import (
	"cmp"
	"context"
	"errors"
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
const allowOutsideTagFlagHelp = "Also tag the objects the manifests name outside their uploads' own uploads/<id>/, at " +
	"their keys or at the keys a release before #1637 read their chunks at, which tag-existing otherwise refuses: the " +
	"files of a direct upload before v0.31.0, at PREFIX/<path>, and the chunks a balance --execute from v0.42.0 to " +
	"v0.51.1 made under the prefix \"uploads\" or in a bucket named \"uploads\". Check the manifests are genuine " +
	"first: a planted one can name any object of the bucket. Never tags another upload's, whose manifest is stored " +
	"in its root, at any depth, or one in the root of an upload of a dataset inside the prefix that holds no " +
	"manifest yet: those are left untagged"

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

// taggedOutside is a data object tag-existing would tag outside the roots of
// the uploads whose manifests it read (#2770).
type taggedOutside struct {
	// at is the key S3 stores it at, which it would be tagged at, and of the
	// key the manifests name when that is another (its prior key, its
	// pre-#1012 twin); "" when at is that key. prior is whether at is its
	// prior key (#1637).
	at, of string
	prior  bool
	// copied is whether at is the copy a resume kept of a file of the
	// uploads named by, under the prefix as path.Join cleaned it (#2126).
	copied bool
	by     []string // the uploads whose manifests name it
	// held is the root of an upload whose manifest is stored there, at any
	// depth (manifest.StoredUploads.Holding), that at is in, and
	// manifestObject whether at is an upload's manifest object: another
	// upload's, which no flag tags. Neither is set for one in no upload's
	// root.
	held           string
	manifestObject bool
	// pending is, for one in no such root, the root of an upload of a
	// dataset inside the prefix that at is in (nestedUploadRoot), which
	// holds no manifest: a run still storing it has saved none yet
	// (#1691), so it may be another upload's, which no flag tags (#2777
	// review, 4); "" for none.
	pending string
}

// taggedRoots returns the roots the uploads of manifests, read under prefix,
// store their objects in: each one's uploads/<id>/, in either form
// (uploadRoots); its root under the prefix as path.Join cleaned it, where a
// direct upload before #2052 stored its files and a resume kept their
// copies (cleanedUploadRoot, #2777 review, 1); and for one that records a
// rooted prefix "/p" and is read from p, which a release before v0.44.0
// stored for s3://b//p, its rooted roots, where its keys resolve
// (manifest.RootedUploadRoots, #2132, #2143), by upload ID. trees are the
// uploads/ trees of the prefix, and of a rooted one's own root.
func taggedRoots(prefix string, manifests []*manifest.Manifest) (roots map[string][]string, trees []string) {
	roots = map[string][]string{}
	trees = manifest.UploadsPrefixes(prefix)
	for _, m := range manifests {
		own := uploadRoots(prefix, m.UploadID)
		if c := cleanedUploadRoot(prefix, m.UploadID); c != "" {
			own = append(own, c)
		}
		if manifest.IsRootedPrefix(m.Prefix) && manifest.NormalizePrefix(m.Prefix) == manifest.NormalizePrefix(prefix) {
			if rooted := manifest.RootedUploadRoots(m); len(rooted) > 0 {
				own = append(own, rooted...)
				if t, ok := strings.CutSuffix(rooted[0], m.UploadID+"/"); ok && t != "" && !slices.Contains(trees, t) {
					trees = append(trees, t)
				}
			}
		}
		roots[m.UploadID] = append(roots[m.UploadID], own...)
	}
	return roots, trees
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

// judgeTaggedOutside judges, before anything is tagged, the data objects
// tag-existing would tag outside the roots of the uploads whose manifests,
// read under prefix, name them (taggedRoots, inNamingRoots, #2770). A manifest's keys are whatever its
// writer wrote, and one planted under the prefix by anyone who may PutObject
// there named any object of the bucket, directly or by the key a release
// before #1637 read a chunk at, which the prefix and bucket it records place:
// tag-existing tagged it, and a lifecycle rule that selects the tag
// transitioned or expired it.
//
// Each object with a key or another key outside those roots is located
// first, where tagDataObject then tags it (dataObject.located), and judged
// where S3 stores it. One stored inside them, or that already carries the
// tag, which tag-existing doesn't change, is tagged as before, and so is one
// in the uploads/<id>/ of another upload of the prefix whose root holds no
// manifest: an upload a prune deleted, which a version it compacted names
// (#1022). One there whose root holds a manifest, one in the root of an
// upload whose manifest is stored there at any depth, and one in no upload's
// root refuse the run, unless allowOutside: it then tags those in no upload's
// root, returned as outside, and keeps the others (dataObject.kept). A
// prior key outside the roots is refused as any other: a balance from v0.42.0
// to v0.51.1 stored its chunks at such a key, under the prefix "uploads" or
// in a bucket named so, and a planted manifest places one anywhere by the
// prefix and bucket it records (#2769).
//
// #2777 review, 1: so is a direct file a release before #2052 stored in the
// prefix as path.Join cleaned it, and a copy of one a resume kept there
// (dataObject.copyRoot), which only Holding guarded, so a version planted
// under x//y had another upload's copy, in x/y/uploads/<its id>/, tagged
// with no flag. In the upload's own root there, they are guarded as before
// (tagDataObject, storedCopies). One shaped like an upload's own object, and
// a compacted version's file of an upload a prune merged into it (o.own,
// o.root), are never tagged, whatever the flags (tagDataObject).
func judgeTaggedOutside(ctx context.Context, api objectTaggingAPI, bucket, prefix string, manifests []*manifest.Manifest,
	objects []dataObject, allowOutside bool) (judged []dataObject, outside []string, err error) {
	roots, trees := taggedRoots(prefix, manifests)
	var idx []int
	for i, o := range objects {
		if o.own || o.root {
			continue
		}
		in := func(k string) bool { return inNamingRoots(roots, o, k) }
		if !in(o.key) || slices.ContainsFunc(o.alts, func(k string) bool { return !in(k) }) {
			idx = append(idx, i)
		}
	}
	judged = slices.Clone(objects)
	if len(idx) == 0 {
		return judged, nil, nil
	}
	stored := manifest.NewStoredUploads(api, bucket)
	found := make([]*taggedOutside, len(idx))
	kept := make([]string, len(idx))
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
				if l.err != nil || inNamingRoots(roots, *o, l.at) || hasChunkTag(l.tags.TagSet) {
					continue
				}
				found[n], kept[n] = judgeTaggedAt(ctx, stored, prefix, trees, *o, l.at)
			}
		}()
	}
	for n := range idx {
		work <- n
	}
	close(work)
	wg.Wait()

	var refused []taggedOutside
	for n, i := range idx {
		if kept[n] != "" {
			judged[i].kept = kept[n]
			continue
		}
		if found[n] != nil {
			refused = append(refused, *found[n])
		}
	}
	slices.SortFunc(refused, func(a, b taggedOutside) int { return cmp.Compare(a.at, b.at) })
	if len(refused) > 0 && !allowOutside {
		return nil, nil, taggedOutsideRefusal(bucket, prefix, refused)
	}
	for n, i := range idx {
		t := found[n]
		switch {
		case t == nil:
		case t.manifestObject:
			judged[i].kept = fmt.Sprintf("outside the roots of the uploads here, and not tagged at %s: it is another "+
				"upload's manifest object, which no flag tags (#2770)", t.at)
		case t.held != "":
			judged[i].kept = fmt.Sprintf("outside the roots of the uploads here, and not tagged at %s: the object there "+
				"may be another upload's (one is stored at %s), which no flag tags (#2770)", t.at, t.held)
		case t.pending != "":
			judged[i].kept = fmt.Sprintf("outside the roots of the uploads here, and not tagged at %s: it is in %s, the "+
				"root of an upload of a dataset inside the prefix, which holds no manifest yet, as a run still storing it "+
				"may not (#1691), so the object there may be another upload's, which no flag tags (#2770)", t.at, t.pending)
		default:
			outside = append(outside, t.at)
		}
	}
	slices.Sort(outside)
	return judged, outside, nil
}

// judgeTaggedAt judges o, found at at, outside the roots of the uploads here,
// under prefix, whose uploads/ trees are trees: nil when it is in the
// uploads/<id>/ of an upload of the prefix whose root holds no manifest,
// which tag-existing tags; else what refuses the run (taggedOutside). kept
// is why it isn't tagged when stored can't tell whether an upload's manifest
// is stored in a root at is in.
func judgeTaggedAt(ctx context.Context, stored *manifest.StoredUploads, prefix string, trees []string, o dataObject,
	at string) (t *taggedOutside, kept string) {
	t = &taggedOutside{at: at, by: o.by, prior: o.prior != "" && at == o.prior, copied: o.copyRoot != ""}
	if at != o.key {
		t.of = o.key
	}
	_, _, name, inTree := treeRootOf(trees, at)
	if inTree && manifest.IsManifestObjectName(name) {
		t.manifestObject = true
		return t, ""
	}
	held, err := stored.Holding(ctx, at)
	if err != nil {
		return nil, fmt.Sprintf("outside the roots of the uploads here, and not tagged at %s: can't check whether "+
			"another upload stores it: %v", at, err)
	}
	if held == "" && inTree {
		return nil, ""
	}
	t.held = held
	if held == "" {
		t.pending = nestedUploadRoot(prefix, at)
	}
	return t, ""
}

// nestedUploadRoot returns the first root of an upload that key is in
// (manifest.UploadRootsOf) in the uploads/ tree of a dataset inside prefix,
// PREFIX/<sub>/uploads/<id>/, or "" for none (#2777 review, 4). A root in
// the tree of the prefix's parent isn't one: a balance before #1637 stored
// the chunks it made under the prefix "uploads" in uploads/<id>/, at their
// prior keys, and a direct upload before v0.31.0 its files at
// <prefix>/<path>, which --allow-outside-objects tags (#2769).
func nestedUploadRoot(prefix, key string) string {
	p := manifest.NormalizePrefix(prefix)
	for _, r := range manifest.UploadRootsOf(key) {
		up := r[:strings.LastIndex(strings.TrimSuffix(r, "/"), "/")+1] // "<base>uploads/"
		base := strings.TrimRight(strings.TrimSuffix(up, "uploads/"), "/")
		if base != p && (p == "" || strings.HasPrefix(base, p+"/")) {
			return r
		}
	}
	return ""
}

// hasChunkTag reports whether tags hold the chunk tag (lifecycle.ChunkTagging).
func hasChunkTag(tags []s3types.Tag) bool {
	return slices.ContainsFunc(tags, func(t s3types.Tag) bool {
		return aws.ToString(t.Key) == lifecycle.ChunkTagKey && aws.ToString(t.Value) == lifecycle.ChunkTagValue
	})
}

// taggedOutsideRefusal is the refusal of tag-existing under prefix in bucket
// for refused, the objects judgeTaggedOutside refuses (#2770), sorted by key.
func taggedOutsideRefusal(bucket, prefix string, refused []taggedOutside) error {
	var b strings.Builder
	fmt.Fprintf(&b, "refusing to tag the data objects under s3://%s/%s, so nothing was tagged: the manifests here name "+
		"%d data object(s) outside the roots their uploads store their objects in, at the keys they name or at another "+
		"key an earlier release stored such an object at, the first %q "+
		"(https://github.com/scttfrdmn/cargoship/issues/2770). Tagged, an object is transitioned or expired by every "+
		"lifecycle rule that selects the tag %s. CargoShip has stored every upload's objects in its own %s<id>/ since "+
		"v0.31.0, and a version a prune compacted names its pruned ancestors' in theirs, which hold no manifest; a "+
		"manifest planted under the prefix by anyone who may write there can name any object of the bucket. Find out "+
		"who wrote those manifests before you change anything. A direct upload before v0.31.0 stored each file at "+
		"<prefix>/<path>", bucket, prefix, len(refused), "s3://"+bucket+"/"+refused[0].at, lifecycle.ChunkTagging,
		manifest.UploadsPrefix(prefix))
	// #2769: and the one genuine layout of a prior key outside the roots.
	if slices.ContainsFunc(refused, func(t taggedOutside) bool { return t.prior }) {
		b.WriteString(", and a balance --execute of a release from v0.42.0 to v0.51.1 stored the chunks it made at the " +
			"key such a release read them at (#1637), under the prefix \"uploads\" or in a bucket named \"uploads\", " +
			"which a manifest planted under the prefix places by the prefix and bucket it records")
	}
	b.WriteString(": once you have checked that the manifests are genuine, --allow-outside-objects tags those in no " +
		"upload's root. No flag tags another upload's, in the root of an upload whose manifest is stored there, at " +
		"any depth, or its manifest, or one in the root of an upload of a dataset inside the prefix that holds no " +
		"manifest yet, as a run still storing it may not: the flag leaves those untagged:")
	for i, t := range refused {
		if i == 10 {
			fmt.Fprintf(&b, "\n  ... and %d more", len(refused)-10)
			break
		}
		where := "in no upload's root"
		switch {
		case t.manifestObject:
			where = "another upload's manifest object"
		case t.held != "":
			where = fmt.Sprintf("in s3://%s/%s, the root of an upload whose manifest is stored there", bucket, t.held)
		case t.pending != "":
			where = fmt.Sprintf("in s3://%s/%s, the root of an upload of a dataset inside the prefix, which holds no "+
				"manifest yet, as a run still storing it may not (#1691)", bucket, t.pending)
		}
		by := strings.Join(t.by, ", ")
		switch {
		case t.copied:
			fmt.Fprintf(&b, "\n  - s3://%s/%s, the copy a resume kept, under the prefix with its // or . or .. "+
				"collapsed, of a file upload %s names: %s", bucket, t.at, by, where)
		case t.prior:
			fmt.Fprintf(&b, "\n  - s3://%s/%s, the key a release before #1637 read s3://%s/%s at, which upload %s names: %s",
				bucket, t.at, bucket, t.of, by, where)
		case t.of != "":
			fmt.Fprintf(&b, "\n  - s3://%s/%s, another key of s3://%s/%s, which upload %s names: %s", bucket, t.at, bucket,
				t.of, by, where)
		default:
			fmt.Fprintf(&b, "\n  - s3://%s/%s, named by upload %s: %s", bucket, t.at, by, where)
		}
	}
	return errors.New(b.String())
}
