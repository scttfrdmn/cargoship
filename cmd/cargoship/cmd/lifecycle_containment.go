package cmd

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// allowOutsideTagFlagHelp is the help of tag-existing's
// --allow-outside-objects (#2770), as prune's flag of that name says it.
const allowOutsideTagFlagHelp = "Also tag the objects the manifests name in no upload's root, at their keys or at the " +
	"keys a release before #1637 read their chunks at, which tag-existing otherwise keeps untagged: the files of a " +
	"direct upload before v0.31.0, at PREFIX/<path>, and the chunks a balance --execute from v0.42.0 to v0.51.1 made " +
	"under the prefix \"uploads\" or in a bucket named \"uploads\". Check the manifests are genuine first: a planted " +
	"one can name any object of the bucket. It changes nothing else: an object in an upload's root, in any spelling " +
	"of its key, of a tree any root of which holds a manifest, that isn't provably the naming upload's is kept " +
	"untagged with it too"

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
	// Outside is whether it is in no upload's root, which
	// --allow-outside-objects tags; it keeps the rest with that flag too.
	Outside bool `json:"outside,omitempty"`
	// AlreadyTagged is whether it carried the tag when it was judged, which
	// tag-existing never removes (the #2777 review, round 2, finding 4).
	AlreadyTagged bool `json:"already_tagged,omitempty"`
	// prior is whether StoredAt is its prior key, and copied whether Key is
	// the copy a resume kept under the prefix as path.Join cleaned it of a
	// file the uploads name (#2126).
	prior, copied bool
}

// at returns where S3 stores k's object.
func (k keptObject) at() string {
	if k.StoredAt != "" {
		return k.StoredAt
	}
	return k.Key
}

// taggedRoots returns the roots the uploads of manifests, read under prefix,
// store their objects in: each one's uploads/<id>/, in either form
// (uploadRoots); its root under the prefix as path.Join cleaned it, where a
// direct upload before #2052 stored its files and a resume kept their
// copies (cleanedUploadRoot, #2777 review, 1); and for one that records a
// rooted prefix "/p" and is read from p, which a release before v0.44.0
// stored for s3://b//p, its rooted roots, where its keys resolve
// (manifest.RootedUploadRoots, #2132, #2143), by upload ID. trees are the
// uploads/ trees of the prefix, and of a rooted one's own root. manifestRoots
// are those of each that its manifest is stored in, which a compaction's
// backup is beside.
func taggedRoots(prefix string, manifests []*manifest.Manifest) (roots, manifestRoots map[string][]string, trees []string) {
	roots, manifestRoots = map[string][]string{}, map[string][]string{}
	trees = manifest.UploadsPrefixes(prefix)
	for _, m := range manifests {
		own := uploadRoots(prefix, m.UploadID)
		if manifest.IsRootedPrefix(m.Prefix) && manifest.NormalizePrefix(m.Prefix) == manifest.NormalizePrefix(prefix) {
			if rooted := manifest.RootedUploadRoots(m); len(rooted) > 0 {
				own = append(own, rooted...)
				if t, ok := strings.CutSuffix(rooted[0], m.UploadID+"/"); ok && t != "" && !slices.Contains(trees, t) {
					trees = append(trees, t)
				}
			}
		}
		manifestRoots[m.UploadID] = append(manifestRoots[m.UploadID], own...)
		if c := cleanedUploadRoot(prefix, m.UploadID); c != "" {
			own = append(own, c)
		}
		roots[m.UploadID] = append(roots[m.UploadID], own...)
	}
	return roots, manifestRoots, trees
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
	roots          map[string][]string
	trees          []string
	// unreadable are the uploads here whose manifests can't be read.
	unreadable map[string]bool
	// compactions says, by upload ID, whether its manifest records that a
	// prune compacted it (compacted), each asked once.
	compactions map[string]*compactionRecordCheck
	// listed is, by each spelling of an uploads/ tree it listed, a root
	// there that holds a manifest, "" for none (treesHolding).
	mu     sync.Mutex
	listed map[string]string
}

// compactionRecordCheck is whether one upload's manifest records a compaction.
type compactionRecordCheck struct {
	once sync.Once
	m    *manifest.Manifest
	// backups are the keys of the backup a prune keeps beside the manifest
	// of a version it compacts (manifest.CompactionBackupSuffix).
	backups []string
	yes     bool
	err     error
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
// Each object with a key or another key outside those roots is located
// first, where tagDataObject then tags it (dataObject.located), and judged
// where S3 stores it (judgeTaggedAt). One stored inside them is tagged as
// before. One that already carries the tag is judged as any other (the #2777
// review, round 2, finding 4): one skipped unjudged was tagged once its tag
// was removed, or the object overwritten, before the tagging pass, which
// reads its tags again; already tagged means only that no PUT is needed
// (putChunkTag). Each other is kept (dataObject.kept), and the rest are
// tagged: the #2777
// review, round 2, as a refusal of the whole run had one unreadable manifest,
// or one planted, keep every other upload's objects untagged. allowOutside
// tags those in no upload's root instead, returned as outside; it changes
// nothing else. A prior key outside the roots is judged as any other: a
// balance from v0.42.0 to v0.51.1 stored its chunks at such a key, under the
// prefix "uploads" or in a bucket named so, and a planted manifest places
// one anywhere by the prefix and bucket it records (#2769).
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
	unreadable []unreadableManifest, objects []dataObject, allowOutside bool) (judged []dataObject, outside []string) {
	roots, manifestRoots, trees := taggedRoots(prefix, manifests)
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
		return judged, nil
	}
	j := &tagJudge{api: api, stored: manifest.NewStoredUploads(api, bucket), bucket: bucket, prefix: prefix, roots: roots,
		trees: trees, unreadable: map[string]bool{}, compactions: map[string]*compactionRecordCheck{}, listed: map[string]string{}}
	for _, u := range unreadable {
		j.unreadable[u.UploadID] = true
	}
	for _, m := range manifests {
		if _, ok := j.compactions[m.UploadID]; !ok {
			c := &compactionRecordCheck{m: m}
			for _, r := range manifestRoots[m.UploadID] {
				c.backups = append(c.backups, r+manifest.ManifestFileNameGZ+manifest.CompactionBackupSuffix)
			}
			j.compactions[m.UploadID] = c
		}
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
				if l.err != nil || inNamingRoots(roots, *o, l.at) {
					continue
				}
				if kept[n] = j.judgeTaggedAt(ctx, *o, l.at); kept[n] != nil && hasChunkTag(l.tags.TagSet) {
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
		case k.Outside && allowOutside:
			outside = append(outside, k.at())
		default:
			judged[i].kept = k
		}
	}
	slices.Sort(outside)
	return judged, outside
}

// judgeTaggedAt judges o, found at at, outside the roots of the uploads whose
// manifests name it: nil when it is tagged, else why it is kept, with
// keptObject.Outside set for one in no upload's root.
//
// One in the uploads/<id>/ of an upload of the prefix whose root holds no
// manifest is a pruned ancestor's only when a manifest that names it records
// that a prune compacted it, which merged that upload's entries into it
// (compacted): the #2777 review, round 2, finding 2, as a planted manifest
// had the chunk of an upload still storing, which has saved no manifest yet
// (#1691), tagged with no flag. One in the root of an upload of the prefix
// whose manifest can't be read is kept: whether it names the object can't be
// told (finding 1).
//
// Finding 3: an upload's root it is in is told by every spelling of its key
// (keySpellings), as one in the root of a dataset nested in the prefix that
// holds no manifest yet was kept only under the prefix as typed, and one
// under the prefix cleaned, rooted, or in a sibling dataset's root a prior
// key places was taken for one in no upload's root and tagged with the flag.
// One in such a root of any tree another root of which, in any spelling,
// holds a manifest is kept (spelledUploadRoots, treesHolding). Only one in
// no root, or in a root of a tree none of whose roots holds one, is in no
// upload's root, as a balance before #1637 stored a chunk under the prefix
// "uploads" at uploads/<id>/… (#2769).
func (j *tagJudge) judgeTaggedAt(ctx context.Context, o dataObject, at string) *keptObject {
	k := &keptObject{Key: o.key, NamedBy: o.by, prior: o.prior != "" && at == o.prior, copied: o.copyRoot != ""}
	if at != o.key {
		k.StoredAt = at
	}
	keep := func(format string, args ...any) *keptObject {
		k.Reason = fmt.Sprintf(format, args...)
		return k
	}
	id, root, name, inTree := treeRootOf(j.trees, at)
	switch {
	case inTree && manifest.IsManifestObjectName(name):
		return keep("it is another upload's manifest object")
	case inTree && j.unreadable[id]:
		return keep("it is in s3://%s/%s, the root of upload %s here, whose manifest can't be read, so whether that "+
			"upload's manifest names it can't be told", j.bucket, root, id)
	}
	spellings := keySpellings(j.prefix, at)
	held, err := j.holding(ctx, spellings)
	if err != nil {
		return keep("can't check whether another upload stores it: %v", err)
	}
	if held != "" {
		return keep("the object there may be another upload's (one is stored at %s)", held)
	}
	if inTree {
		compacted, err := j.compacted(ctx, o.by)
		switch {
		case err != nil:
			return keep("it is in s3://%s/%s, the root of an upload here that holds no manifest, and whether a "+
				"version a prune compacted names it there can't be told: %v", j.bucket, root, err)
		case compacted:
			return nil
		}
		return keep("its root, s3://%s/%s, holds no manifest yet: an upload still storing (#1691), or another's. A "+
			"version a prune compacted names its pruned ancestors' objects in their roots, which hold none, and no "+
			"manifest that names it records a compaction", j.bucket, root)
	}
	// The #2777 review, round 2, finding 3: in the root of an upload in any
	// spelling of its key, of any tree, a dataset's inside the prefix, its
	// parent's or another's, whose root holds no manifest yet, as a run
	// still storing it may not, is another's when another root of that
	// tree, in any spelling, holds one. Only in a tree none of whose roots
	// holds one is it in no upload's root, as a balance before #1637 stored
	// a chunk under the prefix "uploads" at uploads/<id>/… (#2769), which
	// the flag tags.
	roots, trees := spelledUploadRoots(spellings)
	for i, tree := range trees {
		live, err := j.treesHolding(ctx, tree)
		if err != nil {
			return keep("it is in s3://%s/%s, the root of an upload that holds no manifest, and whether another "+
				"root of its tree holds one can't be told: %v", j.bucket, roots[i], err)
		}
		if live != "" {
			return keep("it is in s3://%s/%s, the root of an upload that holds no manifest yet: an upload still "+
				"storing (#1691), or another's, as another root of its tree, s3://%s/%s, holds one", j.bucket, roots[i],
				j.bucket, live)
		}
	}
	k.Outside = true
	if len(roots) > 0 {
		return keep("it is in no upload's root: s3://%s/%s is shaped like one, but no root of its tree holds a "+
			"manifest", j.bucket, roots[0])
	}
	return keep("it is in no upload's root, outside the roots of the uploads that name it")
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
// any depth, that a spelling of a key is in (manifest.StoredUploads.Holding),
// "" for none.
func (j *tagJudge) holding(ctx context.Context, spellings []string) (string, error) {
	for _, k := range spellings {
		held, err := j.stored.Holding(ctx, k)
		if err != nil || held != "" {
			return held, err
		}
	}
	return "", nil
}

// spelledUploadRoots returns, for the spellings of a key, the upload roots
// each is in, deepest first, "<base>/uploads/<id>/" (manifest.UploadRootsOf),
// and their trees, "<base>/uploads/", each once, as dataset prune's judgment
// lists them for one key (upperRoots, #2773), under a name of its own.
func spelledUploadRoots(spellings []string) (roots, trees []string) {
	for _, key := range spellings {
		for _, r := range manifest.UploadRootsOf(key) {
			if !strings.HasPrefix(key, r) {
				continue
			}
			dir := strings.TrimSuffix(r, "/")
			id := dir[strings.LastIndex(dir, "/")+1:]
			tree := strings.TrimSuffix(r, id+"/")
			if !manifest.IsUploadIDSegment(id) || slices.Contains(trees, tree) {
				continue
			}
			roots, trees = append(roots, r), append(trees, tree)
		}
	}
	return roots, trees
}

// treesHolding returns a root of tree, an uploads/ tree, or of another
// spelling of it (treeSpellings), that holds a manifest, final or partial, ""
// for none: a LIST of each spelling for its roots, one per 1,000, and one
// of each root until one holds one, each spelling listed once a run, as
// dataset prune's judgment lists them (#2773).
func (j *tagJudge) treesHolding(ctx context.Context, tree string) (string, error) {
	for _, f := range treeSpellings(tree) {
		j.mu.Lock()
		live, ok := j.listed[f]
		j.mu.Unlock()
		if !ok {
			var err error
			if live, err = j.treeHolding(ctx, f); err != nil {
				return "", err
			}
			j.mu.Lock()
			j.listed[f] = live
			j.mu.Unlock()
		}
		if live != "" {
			return live, nil
		}
	}
	return "", nil
}

// treeSpellings returns tree, "<base>/uploads/", and each spelling of it a
// lister walks, manifest.UploadsPrefixes of its base, as dataset prune's
// treeForms does (#2773).
func treeSpellings(tree string) []string {
	forms := []string{tree}
	for _, f := range manifest.UploadsPrefixes(strings.TrimSuffix(tree, "uploads/")) {
		if !slices.Contains(forms, f) {
			forms = append(forms, f)
		}
	}
	return forms
}

// treeHolding returns a root of tree, one spelling, that holds a manifest,
// as treesHolding asks of it.
func (j *tagJudge) treeHolding(ctx context.Context, tree string) (string, error) {
	p := s3list.NewListObjectsV2Paginator(j.api, &s3.ListObjectsV2Input{Bucket: aws.String(j.bucket),
		Prefix: aws.String(tree), Delimiter: aws.String("/")})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return "", fmt.Errorf("list s3://%s/%s: %w", j.bucket, tree, err)
		}
		for _, cp := range page.CommonPrefixes {
			root := aws.ToString(cp.Prefix)
			if !manifest.IsUploadIDSegment(strings.TrimSuffix(strings.TrimPrefix(root, tree), "/")) {
				continue
			}
			held, err := j.stored.Holding(ctx, root+manifest.ManifestFileNameGZ)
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

// compacted reports whether the manifest of an upload of ids records that a
// prune compacted it, merging the entries of the versions it built on into
// it with the keys their uploads wrote: its compaction record
// (manifest.Manifest.Compaction, since v0.55.0), or the backup prune keeps
// beside the manifest of a version it compacts, which a prune before
// v0.55.0 left the only record (manifest.NoteCompactionBackup). Each upload
// is asked once.
func (j *tagJudge) compacted(ctx context.Context, ids []string) (bool, error) {
	for _, id := range ids {
		c := j.compactions[id]
		if c == nil {
			continue
		}
		c.once.Do(func() {
			if c.yes = c.m.Compaction != nil; c.yes {
				return
			}
			for _, key := range c.backups {
				out, err := s3list.ListObjectsV2(ctx, j.api, &s3.ListObjectsV2Input{Bucket: aws.String(j.bucket), Prefix: aws.String(key),
					MaxKeys: aws.Int32(1)})
				if err != nil {
					c.err = fmt.Errorf("list s3://%s/%s: %w", j.bucket, key, err)
					return
				}
				if slices.ContainsFunc(out.Contents, func(o s3types.Object) bool { return aws.ToString(o.Key) == key }) {
					c.yes = true
					return
				}
			}
		})
		if c.err != nil {
			return false, c.err
		}
		if c.yes {
			return true, nil
		}
	}
	return false, nil
}

// hasChunkTag reports whether tags hold the chunk tag (lifecycle.ChunkTagging).
func hasChunkTag(tags []s3types.Tag) bool {
	return slices.ContainsFunc(tags, func(t s3types.Tag) bool {
		return aws.ToString(t.Key) == lifecycle.ChunkTagKey && aws.ToString(t.Value) == lifecycle.ChunkTagValue
	})
}

// keptSummary is what the run's failure says of kept, the objects it kept
// untagged under prefix in bucket (#2770), in key order: how many, the first
// quoted, and, when any is in no upload's root, which
// --allow-outside-objects tags, the layouts that stored a genuine one there.
func keptSummary(bucket, prefix string, kept []keptObject) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d data object(s) the manifests under s3://%s/%s name were kept untagged, as each may not be "+
		"the naming upload's, the first %q: %s (https://github.com/scttfrdmn/cargoship/issues/2770). Tagged, an "+
		"object is transitioned or expired by every lifecycle rule that selects the tag %s, and a manifest planted "+
		"under the prefix by anyone who may write there can name any object of the bucket. Find out who wrote those "+
		"manifests before you change anything", len(kept), bucket, prefix, "s3://"+bucket+"/"+kept[0].at(),
		kept[0].Reason, lifecycle.ChunkTagging)
	var outside []keptObject
	for _, k := range kept {
		if k.Outside {
			outside = append(outside, k)
		}
	}
	if len(outside) == 0 {
		return b.String()
	}
	fmt.Fprintf(&b, ". %d of them are in no upload's root. CargoShip has stored every upload's objects in its own "+
		"%s<id>/ since v0.31.0; a direct upload before v0.31.0 stored each file at <prefix>/<path>", len(outside),
		manifest.UploadsPrefix(prefix))
	// #2769: and the one genuine layout of a prior key outside the roots.
	if slices.ContainsFunc(outside, func(k keptObject) bool { return k.prior }) {
		b.WriteString(", and a balance --execute of a release from v0.42.0 to v0.51.1 stored the chunks it made at the " +
			"key such a release read them at (#1637), under the prefix \"uploads\" or in a bucket named \"uploads\", " +
			"which a manifest planted under the prefix places by the prefix and bucket it records")
	}
	b.WriteString(": once you have checked that the manifests are genuine, --allow-outside-objects tags those. No " +
		"flag tags one in an upload's root that isn't provably the naming upload's")
	return b.String()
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
