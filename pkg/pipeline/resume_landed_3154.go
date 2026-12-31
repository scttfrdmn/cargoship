package pipeline

import (
	"fmt"
	"slices"
	"strings"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// ManifestStoredWhileResumingError is the error of a resume whose
// create-only write of the final manifest found a final manifest stored at
// the upload's key while it ran (#3154). That one may be an earlier run's
// write that S3 got without answering and stored late (#3136), another run
// of the upload, or another writer's. The run keeps it and deletes nothing,
// and its local state is kept.
//
// The #3154 review, round 2: a resume never judges a final manifest it
// didn't write. Round 0 said the upload ID was taken by another upload;
// round 1 called it the upload's own, read it, and compared what the run
// stored with what it records, to say the upload was complete. Each part
// of that judgement fell short: a resume of a changed source, a stored
// manifest under SSE-KMS, sizes the run didn't record, another writer's
// manifest, another KMS key. So the error says that one was stored, what
// this run sent, by its own records, and `cargoship verify --deep` as the
// way to judge it. Callers return it as it is, with no advice of their own
// to run the resume again: a resume of a changed source starts a new
// upload, and one of the same source finds the manifest and says the upload
// completed, which only verify can say.
type ManifestStoredWhileResumingError struct {
	// What is the write, "final manifest".
	What string
	// UploadID is the upload's ID, and Upload its s3:// URL.
	UploadID, Upload string
	// Roots are the s3:// roots, each up to its uploads/<id>/, that the
	// objects this run sent a PUT for are under, from their keys.
	Roots []string
	// Sent is how many data objects this run sent a PUT for. Unknown is how
	// many of them the run's records don't know the size of, and Bytes the
	// size of the rest.
	Sent, Unknown int
	Bytes         int64
	// Err is the write's error, which wraps manifest.ErrManifestExists.
	Err error
	// Flags are the trust flags the run was given, each with a leading
	// space and its value quoted for the shell, which both commands the
	// error names repeat (the #3154 review, round 3, 1): a verify --deep
	// without them refuses the chain they trust, which reads as the files
	// not restoring. The command that resumes sets them.
	Flags string
}

// Error says a final manifest was stored, that it is kept and the run
// deletes nothing, what the run sent, and how to judge the upload.
func (e *ManifestStoredWhileResumingError) Error() string {
	return fmt.Sprintf("%s: a final manifest was stored at upload %s's key while this resume ran: an earlier run's "+
		"write that S3 stored late, another run of this upload, or another writer. It is kept, and this run deletes "+
		"nothing. %s Check it with `cargoship verify --deep %s%s`: if that passes, `cargoship resume %s%s` records "+
		"the upload as complete; if it fails, the files it names won't restore from this upload: %v", e.What,
		e.UploadID, e.sent(), shellarg.Quote(e.Upload), e.Flags, shellarg.Quote(e.UploadID), e.Flags, e.Err)
}

// sent says what the run sent. The #3154 review, round 3, 3: those of
// unknown size are among the count, so they are "K of them", where "plus K"
// read as more.
func (e *ManifestStoredWhileResumingError) sent() string {
	if e.Sent == 0 {
		return "This run sent no PUT of a data object."
	}
	size := fmt.Sprintf("%d bytes", e.Bytes)
	switch {
	case e.Unknown == e.Sent:
		size = "each of unknown size"
	case e.Unknown > 0:
		size = fmt.Sprintf("%d of them of unknown size, and %d bytes for the rest", e.Unknown, e.Bytes)
	}
	return fmt.Sprintf("This run sent PUTs for %d data object(s) under %s, %s. Those the stored manifest doesn't "+
		"name stay billed.", e.Sent, strings.Join(e.Roots, " and "), size)
}

// Unwrap returns the write's error.
func (e *ManifestStoredWhileResumingError) Unwrap() error { return e.Err }

// storedWhileResuming is manifestWriteError's error for a resume whose
// write of the final manifest, what, failed with err, as a final manifest
// was stored at the key (ManifestStoredWhileResumingError).
func (p *Pipeline) storedWhileResuming(what string, err error) error {
	e := &ManifestStoredWhileResumingError{What: what, UploadID: p.config.UploadID, Err: err,
		Upload: "s3://" + p.config.S3Bucket + "/" + manifest.UploadsPrefix(p.config.S3Prefix) + p.config.UploadID}
	sizes := recordedSizes(p.GetManifest(), p.config.S3Prefix, p.config.S3Bucket)
	dir := "uploads/" + p.config.UploadID + "/"
	for _, key := range p.sentObjectKeys() {
		e.Sent++
		if size, ok := sizes[key]; ok {
			e.Bytes += size
		} else {
			e.Unknown++
		}
		if i := strings.LastIndex(key, dir); i >= 0 {
			if root := "s3://" + p.config.S3Bucket + "/" + key[:i+len(dir)]; !slices.Contains(e.Roots, root) {
				e.Roots = append(e.Roots, root)
			}
		}
	}
	if len(e.Roots) == 0 {
		e.Roots = []string{e.Upload + "/"}
	}
	return e
}

// sentObjectKeys returns the key of every data object this run sent a PUT
// for, each once: the chunks (as a failed run's cleanup gathers them) and
// the direct files.
func (p *Pipeline) sentObjectKeys() []string {
	p.uploadedKeysMu.Lock()
	rel := append([]string(nil), p.uploadedKeys...)
	p.uploadedKeysMu.Unlock()
	if p.multiPrefixUploader != nil {
		rel = append(rel, p.multiPrefixUploader.SentKeys()...)
	}
	if p.s3Uploader != nil {
		rel = append(rel, p.s3Uploader.SentKeys()...)
	}
	var keys []string
	seen := map[string]bool{}
	add := func(k string) {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for _, k := range rel {
		add(objectKeyFor(p.config.S3Prefix, k))
	}
	if p.directUploader != nil {
		for _, k := range p.directUploader.SentKeys() {
			add(k)
		}
	}
	return keys
}

// recordedSizes indexes the size m, this run's manifest, records of each
// object it names, by its key resolved under prefix in bucket: a chunk's
// compressed size, and a direct file's size, which is its object's.
func recordedSizes(m *manifest.Manifest, prefix, bucket string) map[string]int64 {
	out := map[string]int64{}
	if m == nil {
		return out
	}
	at := prefix
	if m.Prefix != "" {
		at = m.Prefix
	}
	for _, c := range m.Chunks {
		out[manifest.ResolveObjectKey(at, bucket, c.S3Key)] = c.CompressedSize
	}
	for _, f := range m.Files {
		if key := manifest.ResolveObjectKey(at, bucket, f.S3Key); f.S3Key != "" {
			if _, chunk := out[key]; !chunk {
				out[key] = f.Size
			}
		}
	}
	return out
}
