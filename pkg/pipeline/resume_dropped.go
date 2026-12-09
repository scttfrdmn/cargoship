package pipeline

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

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
			stored: manifest.StoredChunkSize(&c, version)}
		if o.stored <= 0 {
			o.stored, o.estimated = bytes, true
		}
		out[key] = o
	}
	for _, f := range p.replacedFiles {
		out[f.S3Key] = replacedObject{key: f.S3Key, bytes: f.Size, stored: f.Size,
			what: fmt.Sprintf("the stored copy of %s, a file the source no longer has", f.Path)}
	}
	return out
}

// total is o as Result.Undeleted counts it: one object.
func (o replacedObject) total() ClassTotal {
	return ClassTotal{Bytes: o.bytes, Stored: o.stored, Objects: 1, Estimated: o.estimated}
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
}

// addUndeleted adds what deleteReplaced couldn't delete to r (#1959): to
// Undeleted, and to StoredByClass, under the class each is in, with what S3
// stores of it and whether that is an estimate (#1702, #2094 review).
func (p *Pipeline) addUndeleted(r *Result) {
	for class, t := range p.undeleted {
		r.Undeleted.add(t)
		if r.StoredByClass == nil {
			r.StoredByClass = make(map[types.StorageClass]ClassTotal, 1)
		}
		sum := r.StoredByClass[class]
		sum.add(t)
		r.StoredByClass[class] = sum
	}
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
