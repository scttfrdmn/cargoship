package pipeline

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// ManifestStoredWhileResumingError is the error of a resume whose
// create-only write of the final manifest found a final manifest stored at
// the upload's key while it ran (#3154). That one may be an earlier run's
// write that S3 got without answering and stored late (#3136), another run
// of the upload, or another writer's. The run keeps it and deletes
// nothing, its local state included (the #3154 review, round 5, 1).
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
	// not restoring. Round 4, 1: they are the run's own
	// (PipelineConfig.TrustFlags), so each print of the error names them.
	Flags string
	// Local is whether this host has a local resume state of the upload as
	// the error is built, or can't tell (localState): the #3154 review,
	// round 5, 2. With one, a verify --deep that passes is followed by the
	// `cargoship resume` that reads it, which records the upload as
	// complete. With none, nothing more needs running.
	Local bool
	// Cycle is the sync cycle the resumed upload is, "" for an upload's: the
	// run's, or, for a run with none, the one the upload's local state of
	// this source and destination recorded as the run started
	// (Pipeline.resumedCycle): the #3154 review, rounds 8 and 9. Round 6, 3:
	// a ghostship cycle's error names no `cargoship resume`, as the agent
	// goes on by itself.
	Cycle string
	// Remedy is what to do when verify --deep still fails once a read it
	// names as refused, or a missing flag, is fixed (remedy): store the
	// source anew, with the command and the flags that keep its
	// encryption, and only once that verifies, remove the local state. A
	// ghostship cycle's has no command to name (#3198).
	Remedy string
}

// Error says a final manifest was stored, that it is kept and the run
// deletes nothing, what the run sent, and how to judge the upload: verify
// --deep, and what to run when it passes, by the host's local state of the
// upload (Local) and the cycle (Cycle), or when it fails.
//
// The #3154 review, round 6, 1 and 2: the advice doesn't sort a verify's
// failures by what it reports. A deep verify reports a read S3 or KMS
// refused as a missing object, and a manifest it can't load, or chunks it
// can't verify or that are archived, as neither corrupted nor missing. So a
// failure has one way on, with an end: fix a refused read or a missing flag
// it names, and if it still fails, store the source anew (Remedy). Nothing
// is deleted before that new upload verifies.
func (e *ManifestStoredWhileResumingError) Error() string {
	local := ""
	passes := fmt.Sprintf("`cargoship resume %s%s` records the upload as complete", shellarg.Quote(e.UploadID), e.Flags)
	if !e.Local {
		local = " This host has no local resume state of the upload."
		passes = "the upload is complete as stored, and nothing more needs running"
	}
	if e.Cycle == resume.CycleGhostship {
		passes = "nothing more needs running, and the agent goes on"
	}
	return fmt.Sprintf("%s: a final manifest was stored at upload %s's key while this resume ran: an earlier run's "+
		"write that S3 stored late, another run of this upload, or another writer. It is kept, and this run deletes "+
		"nothing.%s %s Check it with `cargoship verify --deep %s%s`. If that passes, %s. If it fails, and names a "+
		"read that was refused (AccessDenied, a KMS denial, throttling) or a missing flag, fix that and run it "+
		"again. If it still fails, or fails any other way, the upload isn't proved: %s: %v", e.What, e.UploadID,
		local, e.sent(), shellarg.Quote(e.Upload), e.Flags, passes, e.Remedy, e.Err)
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
// was stored at the key (ManifestStoredWhileResumingError). The #3154
// review, round 4: complete as it is built, with the run's trust flags, so
// each print of it is the same. Round 5, 2: and with what to run by the
// local state there is as it is built (localState). Round 9: and by the
// cycle, the run's (SyncCycle), which its saves record and the user ran, or,
// for a run with none, as `upload --resume` is, the one the upload's state
// of this source and destination recorded as the run started
// (resumedCycle). Round 7 read it from the state there as the error is
// built, which may be one this run saved under the ID (round 8); round 8
// had the state's beat the run's, and took a state's of another source.
func (p *Pipeline) storedWhileResuming(what string, err error) error {
	local, cycle := localState(p.config.UploadID), cmp.Or(p.config.SyncCycle, p.resumedCycle)
	e := &ManifestStoredWhileResumingError{What: what, UploadID: p.config.UploadID, Err: err,
		Upload: "s3://" + p.config.S3Bucket + "/" + manifest.UploadsPrefix(p.config.S3Prefix) + p.config.UploadID,
		Flags:  p.config.TrustFlags, Local: local, Cycle: cycle, Remedy: p.remedy(local, cycle)}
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

// localState reports whether this host has a local resume state of upload
// id, or can't tell (the #3154 review, round 5, 2). Only a read that finds
// no file says it has none: one that fails any other way, as on a state
// directory it may not read, says nothing of whether one is there.
// resume.StateExists, false on any error of its stat, would take that for
// none.
//
// The #3154 review, round 7, 2: `upload --resume` of a sync's or a
// ghostship cycle's state runs with no SyncCycle, as it doesn't apply the
// state's settings, so the cycle the advice keys on, for a run with none,
// is the state's. Round 8: as it was read when the run started
// (Pipeline.resumedCycle), not from the state here now. That is kept rather
// than set on the run's config, since SyncCycle also has a run skip its
// failure's cleanup and its sweep, and records the cycle in the state it
// saves.
func localState(id string) bool {
	_, err := resume.LoadState(id)
	return !errors.Is(err, resume.ErrStateNotFound)
}

// remedy is what a resume does when the verify of the final manifest
// stored at its key still fails (ManifestStoredWhileResumingError.Remedy):
// store the source anew, with the flags that keep its encryption. An
// upload's is a new `cargoship upload`, and a sync's a `cargoship sync
// --force`, which reuses nothing stored before, with the trust flags its
// version chain takes: the next sync builds on the version it stores, the
// newest, which it reads from S3.
//
// The #3154 review, round 6: the local state, when the host has one
// (local), is removed by `cargoship resume clean` only once the new upload
// verifies. A failed verify doesn't prove the upload bad (a read S3 or KMS
// refused reads as a missing object), and the state may be the only one
// of an upload that is complete, so a misread failure costs a new upload,
// never the state. Round 7, 1: and until then, the new upload is given
// --force-restart, which skips the look for an interrupted upload of the
// source. In a terminal, that look finds the state, asks to resume it, and
// a yes resumes this upload, which says it already completed. A sync looks
// for no state to resume.
//
// Round 5, 4: a ghostship cycle's names no command (#3198). The agent's
// next cycle builds on the version stored at the key (its pending version,
// settlePendingVersion), and an agent that can't read the dataset builds
// on its manifest cache, which a sync run beside it doesn't move.
func (p *Pipeline) remedy(local bool, cycle string) string {
	c := p.config
	dest := "s3://" + c.S3Bucket
	if c.S3Prefix != "" {
		dest += "/" + c.S3Prefix
	}
	at := shellarg.Quote(c.SourcePath) + " " + shellarg.Quote(dest)
	var store, stored string
	switch cycle {
	case resume.CycleGhostship:
		return "the agent's later cycles may build on this version, so the files they leave unchanged may not " +
			"restore either, and no command yet stores the dataset afresh in a way the agent follows (#3198)"
	case resume.CycleSync:
		store, stored = "store the source as a full version with `cargoship sync "+at+" --force"+c.encryptionFlags()+
			c.TrustFlags+"`", "version"
	default:
		restart := ""
		if local {
			restart = " --force-restart"
		}
		store, stored = "store the source as a new upload with `cargoship upload "+at+c.encryptionFlags()+restart+"`",
			"upload"
	}
	if local {
		store += ". Once that " + stored + " verifies, `cargoship resume clean " + shellarg.Quote(c.UploadID) +
			"` removes this one's local state"
	}
	return store
}

// encryptionFlags are the flags, each with a leading space, that store an
// upload under c's encryption: its KMS key, and an encrypted manifest.
func (c *PipelineConfig) encryptionFlags() string {
	var flags string
	if k := c.dataKMSKeyID(); k != "" {
		flags += " --kms-key-id " + shellarg.Quote(k)
	}
	if c.EncryptManifest {
		flags += " --encrypt-manifest"
	}
	return flags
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
