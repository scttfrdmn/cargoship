package pipeline

import (
	"context"
	"fmt"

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
}

// replacedObjects returns the objects of p.replacedChunks and
// p.replacedFiles, by key. A chunk counts the bytes of the files the
// interrupted run stored in it, as one a resume skips does; a direct file,
// its size.
func (p *Pipeline) replacedObjects() map[string]replacedObject {
	out := make(map[string]replacedObject, len(p.replacedChunks)+len(p.replacedFiles))
	for _, c := range p.replacedChunks {
		key := objectKeyFor(p.config.S3Prefix, c.S3Key)
		var bytes int64
		if p.resumeIdx != nil {
			bytes = p.resumeIdx.perChunkBytes[c.S3Key]
		}
		out[key] = replacedObject{key: key, what: "a stored chunk this resume left out of the manifest", bytes: bytes}
	}
	for _, f := range p.replacedFiles {
		out[f.S3Key] = replacedObject{key: f.S3Key, bytes: f.Size,
			what: fmt.Sprintf("the stored copy of %s, a file the source no longer has", f.Path)}
	}
	return out
}

// noteUndeleted counts o, an object deleteReplaced couldn't delete, in its
// storage class (#1959): the class S3 lists it in under --auto-tier, as a
// resume finds a stored chunk's (resumedClass), and the upload's otherwise.
func (p *Pipeline) noteUndeleted(ctx context.Context, o replacedObject) {
	class := p.resumedClass(ctx, o.key, types.StorageClass(p.config.S3StorageClass))
	if class == "" {
		class = types.StorageClassStandard
	}
	if p.undeleted == nil {
		p.undeleted = make(map[types.StorageClass]ClassTotal, 1)
	}
	t := p.undeleted[class]
	t.Bytes += o.bytes
	t.Objects++
	p.undeleted[class] = t
}

// addUndeleted adds what deleteReplaced couldn't delete to r (#1959): to
// Undeleted, and to StoredByClass, under the class each is in.
func (p *Pipeline) addUndeleted(r *Result) {
	for class, t := range p.undeleted {
		r.Undeleted.Bytes += t.Bytes
		r.Undeleted.Objects += t.Objects
		if r.StoredByClass == nil {
			r.StoredByClass = make(map[types.StorageClass]ClassTotal, 1)
		}
		sum := r.StoredByClass[class]
		sum.Bytes += t.Bytes
		sum.Objects += t.Objects
		r.StoredByClass[class] = sum
	}
}

// plural returns one when n is 1, and many otherwise.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
