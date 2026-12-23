package pipeline

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// replacedDirectFiles returns those of dropped, the entries a resume left out
// of m because the source no longer has their files (WithoutEntries), whose
// objects it deletes once m is stored (#1959). In direct mode each file is an
// object of its own, and it is deleted unless an entry m lists, a duplicate's,
// names it too. A chunked upload's entries are in chunks, which
// WithoutUnboundChunks leaves out once no file is bound to them.
func (p *Pipeline) replacedDirectFiles(m *manifest.Manifest, dropped []manifest.FileEntry) []manifest.FileEntry {
	if len(dropped) == 0 || p.directUploader == nil {
		return nil
	}
	bound := make(map[string]bool, len(m.Files))
	for _, f := range m.Files {
		for _, k := range []string{f.S3Key, f.OriginalS3Key} {
			if k != "" {
				bound[k] = true
			}
		}
	}
	var out []manifest.FileEntry
	for _, f := range dropped {
		if f.S3Key == "" || bound[f.S3Key] {
			continue
		}
		bound[f.S3Key] = true
		out = append(out, f)
	}
	return out
}

// replacedObject is a stored object a resume left out of its final manifest:
// its key, what it is, and the bytes the budget counts of it.
type replacedObject struct {
	key   string
	what  string
	bytes int64
	// stored is what S3 stores of it: the size the HEAD deleteReplaced
	// sends of it reads (replacedClasses, #2115 review), else as
	// replacedObjects gives it, estimated when that isn't known
	// (ClassTotal.Estimated).
	stored    int64
	estimated bool
	// chunk is whether it is a chunk's object; a direct file's otherwise.
	chunk bool
}

// replacedObjects returns the objects of p.replacedChunks and
// p.replacedFiles, by key. A chunk counts the bytes of the files the
// interrupted run stored in it, as one a resume skips does, and is stored as
// its object's size where its entry records that (manifest.StoredChunkSize),
// else as those bytes, an estimate (#2094 review); a direct file, its size.
func (p *Pipeline) replacedObjects() map[string]replacedObject {
	out := make(map[string]replacedObject, len(p.replacedChunks)+len(p.replacedFiles))
	for _, c := range p.replacedChunks {
		key := objectKeyFor(p.config.S3Prefix, c.S3Key)
		var bytes int64
		var version string
		if p.resumeIdx != nil {
			bytes, version = p.resumeIdx.perChunkBytes[c.S3Key], p.resumeIdx.version
		}
		o := replacedObject{key: key, what: "a stored chunk this resume left out of the manifest", bytes: bytes,
			stored: manifest.StoredChunkSize(&c, version), chunk: true}
		if o.stored <= 0 {
			o.stored, o.estimated = bytes, true
		}
		out[key] = o
	}
	for _, f := range p.replacedFiles {
		what := fmt.Sprintf("the stored copy of %s, a file the source no longer has", f.Path)
		if p.replacedCopies[f.S3Key] { // #2310
			what = fmt.Sprintf("the stored copy of %s as it was, a file this resume recorded as a copy of another", f.Path)
		}
		out[f.S3Key] = replacedObject{key: f.S3Key, bytes: f.Size, stored: f.Size, what: what}
	}
	return out
}

// total is o as Result.Undeleted counts it: one object.
func (o replacedObject) total() ClassTotal {
	return ClassTotal{Bytes: o.bytes, Stored: o.stored, Objects: 1, Estimated: o.estimated}
}

// replacedScope says whose object the key of a replacedObject names (#2113).
type replacedScope int

const (
	// replacedOwn is a data object in the upload's own root (sweepRoots): a
	// chunk under uploads/<id>/shard-<n>/, or a direct file under
	// uploads/<id>/files/.
	replacedOwn replacedScope = iota
	// replacedCleaned is a direct file in the files/ root that a direct
	// upload before #2052 stored its files in, under the prefix as path.Join
	// cleaned it (cleanedFilesRoot). That root is in the uploads/ tree of the
	// dataset at the cleaned prefix, the bucket root's for a prefix that
	// cleans to it, so the file is the upload's only when no upload's
	// manifest is stored there (#2088 review, H1).
	replacedCleaned
	// replacedInRoot is another object in the upload's own root: its
	// manifest, or a file a direct upload from v0.31.0 to v0.43.x stored
	// beside it, before files/ (#1020), or an object of the other kind, a
	// chunk's entry naming a file or a file's naming a chunk (#2114 review).
	replacedInRoot
	// replacedOther is any other key: another upload's object, one outside
	// every upload, or a key with a segment a store can take for another key
	// (plainSegments).
	replacedOther
)

// scopeOf returns the scope of key, the object of a chunk (chunk) or a direct
// file that this resume left out of its manifest, and the root it is in, for
// one in the upload's own root.
func (p *Pipeline) scopeOf(key string, chunk bool) (scope replacedScope, root string) {
	dir := DirectFilesSegment + "/"
	if chunk {
		dir = "shard-"
	}
	for _, r := range p.sweepRoots() {
		if rel, ok := strings.CutPrefix(key, r); ok && plainSegments(rel) {
			if strings.HasPrefix(rel, dir) {
				return replacedOwn, r
			}
			return replacedInRoot, r
		}
	}
	if chunk {
		return replacedOther, ""
	}
	if r := p.cleanedFilesRoot(); r != "" {
		if rel, ok := strings.CutPrefix(key, r); ok && plainSegments(rel) {
			return replacedCleaned, r
		}
	}
	return replacedOther, ""
}

// cleanedFilesRoot returns the files/ root a direct upload before #2052
// stored this upload's files in, under the prefix as path.Join cleaned it, or
// "" when that is the prefix as typed. It is manifest.CleanedFilesRoot, or,
// for a prefix that cleans to the bucket root (cleansToRoot), the bucket
// root's uploads/<id>/files/. CleanedFilesRoot names none there, so the
// readers never take a bucket-root upload's files for this one's. A resume
// stores each file the source still has again, under the prefix as typed
// (storedAtKey), and deletes there the copy of one the source no longer has.
func (p *Pipeline) cleanedFilesRoot() string {
	id := p.config.UploadID
	if root := manifest.CleanedFilesRoot(p.config.S3Prefix, id); root != "" {
		return root
	}
	if !cleansToRoot(p.config.S3Prefix) || !manifest.IsUploadIDSegment(id) {
		return ""
	}
	return manifest.UploadKey("", id, DirectFilesSegment+"/")
}

// plainSegments reports whether rel, a key below a root, has no ".", ".."
// or empty segment. A store that maps keys onto a filesystem, or resolves
// the dot segments of a request's path, can take a key with one for another
// object's, one outside the root (#2113).
func plainSegments(rel string) bool {
	for seg := range strings.SplitSeq(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// ownReplaced returns those of objects, what this resume left out of its
// manifest (replacedObjects), that are the upload's own, and those it can't
// tell are, with why (#2113).
//
// Each object's key comes from the partial manifest: a direct file's as its
// entry records it, a chunk's as objectKeyFor resolves its entry's key.
// Nothing checked that the key was the upload's, so an entry naming another
// upload's file, or the upload's own manifest, had it deleted once the
// resume stored its manifest, and booked as its deletion. An object is the
// upload's own when its key is a chunk's or a file's in the upload's own root
// (replacedOwn), as the sweep deletes only those (#2043), or a file's under
// the prefix cleaned whose root holds no upload's manifest (replacedCleaned),
// as `cargoship delete` deletes one there (#2088 review, H1). One whose root
// can't be listed is unchecked (noteUnchecked). Any other is kept, and said
// on stderr, naming it; the budget doesn't count it, as it may be another
// upload's, or, in the upload's own root, isn't a chunk or file it stored.
func (p *Pipeline) ownReplaced(ctx context.Context, client s3.ListObjectsV2APIClient, objects map[string]replacedObject) (
	own map[string]replacedObject, unchecked map[string]error) {
	own = make(map[string]replacedObject, len(objects))
	var stored *manifest.StoredUploads
	for _, key := range slices.Sorted(maps.Keys(objects)) {
		o := objects[key]
		scope, in := p.scopeOf(key, o.chunk)
		switch scope {
		case replacedOwn:
			own[key] = o
			continue
		case replacedInRoot:
			_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Kept s3://%s/%s, %s: it is in upload %s's root, s3://%s/%s, but isn't one of "+
				"its chunks or files there. The resume doesn't delete it, and the budget doesn't count it\n",
				p.config.S3Bucket, key, o.what, p.config.UploadID, p.config.S3Bucket, in)
			continue
		case replacedCleaned:
			if stored == nil {
				stored = manifest.NewStoredUploads(client, p.config.S3Bucket)
			}
			root, err := stored.Holding(ctx, key)
			switch {
			case err != nil:
				if unchecked == nil {
					unchecked = map[string]error{}
				}
				unchecked[key] = err
			case root != "":
				_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Kept s3://%s/%s, %s: an upload's manifest is stored in s3://%s/%s, the root "+
					"it is in, so it may be that upload's. The resume doesn't delete it, and the budget doesn't count it\n",
					p.config.S3Bucket, key, o.what, p.config.S3Bucket, root)
			default:
				own[key] = o
			}
			continue
		}
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Kept s3://%s/%s, %s: it isn't a chunk or file in upload %s's own root, s3://%s/%s, "+
			"so it may be another upload's object. The resume doesn't delete it, and the budget doesn't count it\n",
			p.config.S3Bucket, key, o.what, p.config.UploadID, p.config.S3Bucket, p.sweepRoots()[0])
	}
	return own, unchecked
}

// noteUnchecked says, of each of unchecked, an object of objects whose root
// ownReplaced couldn't list, that the resume keeps it, and counts it with
// count, unless it is gone. It is most likely the upload's, so the budget
// counts it, erring high, as it does an object the resume couldn't delete
// (#1959).
func (p *Pipeline) noteUnchecked(objects map[string]replacedObject, unchecked map[string]error, gone map[string]bool,
	count func(key string, o replacedObject)) {
	root := strings.TrimSuffix(p.cleanedFilesRoot(), DirectFilesSegment+"/")
	for _, key := range slices.Sorted(maps.Keys(unchecked)) {
		o, ok := objects[key]
		if !ok || gone[key] {
			continue
		}
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Kept s3://%s/%s, %s: the resume couldn't check whether an upload's manifest is "+
			"stored in s3://%s/%s, the root it is in (%v), so it may be that upload's. The resume doesn't delete it; "+
			"the budget counts it, as it counts an object the resume couldn't delete\n",
			p.config.S3Bucket, key, o.what, p.config.S3Bucket, root, unchecked[key])
		count(key, o)
	}
}

// noteUndeleted counts o, an object deleteReplaced couldn't delete, in its
// storage class (#1959): the class S3 lists it in under --auto-tier, as a
// resume finds a stored chunk's (resumedClass), and the upload's otherwise.
// The listing's size is what S3 stores of it (resumedSize, #2094 review).
func (p *Pipeline) noteUndeleted(ctx context.Context, o replacedObject) {
	t := o.total()
	if n, ok := p.resumedSize(ctx, o.key); ok {
		t.Stored, t.Estimated = n, false
	}
	p.noteUndeletedIn(p.resumedClass(ctx, o.key, types.StorageClass(p.config.S3StorageClass)), t)
}

// noteUndeletedIn counts objects, of bytes in class, that a resume left
// under its upload, billed with no manifest naming them, in
// Result.Undeleted: those deleteReplaced couldn't delete (#1959), and those
// of a stopped run that the sweep couldn't delete or abort (#2004). An open
// multipart upload's parts count their bytes and no object. A class of "" is
// STANDARD.
func (p *Pipeline) noteUndeletedIn(class types.StorageClass, o ClassTotal) {
	if class == "" {
		class = types.StorageClassStandard
	}
	if p.undeleted == nil {
		p.undeleted = make(map[types.StorageClass]ClassTotal, 1)
	}
	t := p.undeleted[class]
	t.add(o)
	p.undeleted[class] = t
}

// noteReplacedDeleted counts o, an object in class that deleteReplaced
// deleted, in Result.ReplacedDeleted (#2049). A class of "" is STANDARD.
//
// #2110 item 3: o is replacedObject.total, as Undeleted counts one it
// couldn't delete, with what S3 stores of it. It counted the bytes of a
// chunk's files alone, which recordResumeCost closed as what S3 stores of a
// measured class, and charged early deletion on: 4096 B of a chunk S3
// stores 200 B of.
func (p *Pipeline) noteReplacedDeleted(class types.StorageClass, o ClassTotal) {
	if class == "" {
		class = types.StorageClassStandard
	}
	if p.replacedDeleted == nil {
		p.replacedDeleted = make(map[types.StorageClass]ClassTotal, 1)
	}
	t := p.replacedDeleted[class]
	t.add(o)
	p.replacedDeleted[class] = t
	// #2275: and its size, unless what S3 stores of it is an estimate.
	if p.replacedSmall == nil {
		p.replacedSmall = make(map[types.StorageClass]SmallTotal, 1)
	}
	sized := p.replacedSmall[class]
	sized.add(o)
	p.replacedSmall[class] = sized
}

// addUndeleted adds what deleteReplaced couldn't delete to r (#1959): to
// Undeleted, and to StoredByClass, under the class each is in, with what S3
// stores of it and whether that is an estimate (#1702, #2094 review).
// #2199: and to ResumedByClass, since a run before the resume stored it.
func (p *Pipeline) addUndeleted(r *Result) {
	for _, t := range p.undeleted {
		r.Undeleted.add(t)
	}
	addClassTotals(&r.StoredByClass, p.undeleted)
	addClassTotals(&r.ResumedByClass, p.undeleted)
}

// droppedNamed is how many of the files a resume left out noteDropped names.
const droppedNamed = 10

// noteDropped tells w which files the resume of m left out because the
// source no longer has them (#1959 review round 1, F3): dropped, the entries
// WithoutEntries left out, by how many files they are, then the paths of the
// first droppedNamed, relative to m's source root. It says nothing when there
// are none. A version that tracks deletes records them deleted
// (WithTombstones), and the note says so.
func noteDropped(w io.Writer, m *manifest.Manifest, dropped []manifest.FileEntry) {
	var paths []string
	seen := make(map[string]bool, len(dropped))
	for _, f := range dropped {
		if !seen[f.Path] {
			seen[f.Path] = true
			paths = append(paths, f.Path)
		}
	}
	if len(paths) == 0 {
		return
	}
	slices.Sort(paths)
	n := len(paths)
	them := plural(n, "it", "them")
	and := ""
	if m.PreviousManifestID != "" && m.TrackDeletes != nil && *m.TrackDeletes {
		and = ", and records " + them + " deleted"
	}
	_, _ = fmt.Fprintf(w, "⚠️  %d %s upload %s stored %s not in %s now, so the resume leaves %s out of the upload%s:\n",
		n, plural(n, "file", "files"), m.UploadID, plural(n, "is", "are"), m.SourcePath, them, and)
	for _, path := range paths[:min(len(paths), droppedNamed)] {
		_, _ = fmt.Fprintf(w, "     %s\n", relToSource(m.SourcePath, path))
	}
	if n := len(paths) - droppedNamed; n > 0 {
		_, _ = fmt.Fprintf(w, "     and %d more\n", n)
	}
}

// relToSource is path, a manifest entry's, relative to root, the manifest's
// source root, both slash-separated; path itself when it isn't below root.
func relToSource(root, path string) string {
	if root == "" {
		return path
	}
	if rel, ok := strings.CutPrefix(path, strings.TrimSuffix(root, "/")+"/"); ok && rel != "" {
		return rel
	}
	return path
}

// plural returns one when n is 1, and many otherwise.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
