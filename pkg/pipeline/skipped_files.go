package pipeline

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/internal/changetime"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// SkipReason says why a run left a file out of its upload (#1766).
type SkipReason string

const (
	// SkipVanished is a file that was gone when the run went to read it: it
	// was deleted, or a directory on its path was, after the scan.
	SkipVanished SkipReason = "vanished"
	// SkipReplaced is a file another one was renamed over after the scan, as
	// an editor's or rsync's save does: the file opened isn't the one the
	// scan found (#1711, #1732).
	SkipReplaced SkipReason = "replaced"
	// SkipChanged is a file that changed while it was read: its size,
	// modification time or status change time (on Windows since #2418)
	// differed once the read was over (#910, #1015, #2200). One archived
	// among two or more others was read three times first; one uploaded as
	// its own object was sent three times.
	SkipChanged SkipReason = "changed"
)

// SkippedFile is a file a run left out of its upload because it vanished,
// was replaced, or changed while it was read (#1766). The run stores and
// records every other file and writes its manifest, which doesn't list this
// one: the next run finds it as it is then. Nothing the manifest names holds
// its bytes.
type SkippedFile struct {
	// Path is the file's path as the scan found it, slash-separated.
	Path string `json:"path"`
	// Reason is why it was left out.
	Reason SkipReason `json:"reason"`
	// Detail is what the read found: the error it was left out for.
	Detail string `json:"detail"`

	// object is the direct object a PUT stored of the file before the run
	// found it had changed during the read (#1015), which no manifest names:
	// the run deletes it once its manifest is stored. nil when none was sent.
	object *skippedObject
}

// skippedObject is the direct object a skipped file's PUTs left (#2311).
type skippedObject struct {
	key   string             // the full object key
	class types.StorageClass // the class it was stored in
	size  int64              // the bytes it holds
}

// skippedFileError is the error a read returns for a file it leaves out
// (#1766), which the stage records on its job rather than fail it.
type skippedFileError struct{ file SkippedFile }

func (e *skippedFileError) Error() string { return e.file.Detail }

// skipFor returns the SkippedFile for file, whose read failed with err, and
// true when err is one a run leaves the file out for (#1766): the file
// vanished, was replaced, or changed while it was read. Any other failure,
// such as permission denied, a link swapped in on its path (#1711), or the
// source root gone, fails the run as before.
func skipFor(file chunking.File, err error) (SkippedFile, bool) {
	if err == nil {
		return SkippedFile{}, false
	}
	var skipped *skippedFileError
	if errors.As(err, &skipped) {
		return skipped.file, true
	}
	reason, detail, ok := skipReason(file.Path, err)
	if !ok {
		return SkippedFile{}, false
	}
	return SkippedFile{Path: file.Path, Reason: reason, Detail: detail.Error()}, true
}

// skipWhole is skipFor for a file the archiver reads whole. A part of a split
// file isn't left out: the file's other parts are in other chunks, and a
// manifest that listed some of them would restore a file with a hole. Its
// read failing fails the run, as before.
func skipWhole(file chunking.File, err error) (SkippedFile, bool) {
	if file.TotalParts > 1 {
		return SkippedFile{}, false
	}
	return skipFor(file, err)
}

// skipReason is skipFor's judgement of err, a read of path's error, and the
// error in its chain that says what the read found.
func skipReason(path string, err error) (SkipReason, error, bool) {
	var changed *changedWhileReadError
	if errors.As(err, &changed) {
		return SkipChanged, changed, true
	}
	var replaced *identityChangedError
	if errors.As(err, &replaced) {
		return SkipReplaced, replaced, true
	}
	// The open's error for a file, or a directory on its path, that is gone
	// names the file (componentError). One for the source root names the
	// root: a root that is gone, as a share that unmounted leaves, fails.
	var pe *fs.PathError
	if errors.As(err, &pe) && samePath(pe.Path, path) && errors.Is(pe.Err, fs.ErrNotExist) {
		return SkipVanished, pe, true
	}
	return "", nil, false
}

// samePath reports whether a and b, either slash-separated or not, name the
// same path.
func samePath(a, b string) bool {
	return filepath.Clean(filepath.FromSlash(a)) == filepath.Clean(filepath.FromSlash(b))
}

// everyFileSkipped is the error of an archive of files, skipped of which it
// left out (#1766): an *everyFileSkippedError when it left out every one,
// else nil.
func everyFileSkipped(job *Job, files []chunking.File, skipped int) error {
	if skipped == 0 || skipped < len(files) {
		return nil
	}
	return &everyFileSkippedError{files: job.SkippedFiles()}
}

// padArchiveEntry writes n zero bytes to tw's current entry: the rest of a
// member whose file shrank while it was read (#910, #1766), which keeps the
// tar whole. The run leaves the file out, so nothing names the member.
func padArchiveEntry(tw *tar.Writer, n int64) error {
	zeros := make([]byte, 32<<10)
	for n > 0 {
		if n < int64(len(zeros)) {
			zeros = zeros[:n]
		}
		w, err := tw.Write(zeros)
		if err != nil {
			return err
		}
		n -= int64(w)
	}
	return nil
}

// noteSkipped records that the job's stage left file out (#1766): nothing
// is recorded for it, it isn't bound to the chunk (boundFiles), and its
// offset in the chunk's tar, if its member was written, is dropped. Safe for
// concurrent use.
func (j *Job) noteSkipped(file chunking.File, sk SkippedFile) {
	key := fileChecksumKey(file)
	j.fileArchiveOffsetsMu.Lock()
	delete(j.fileArchiveOffsets, key)
	j.fileArchiveOffsetsMu.Unlock()
	j.archivedMu.Lock()
	defer j.archivedMu.Unlock()
	delete(j.archived, key)
	if j.skippedKeys == nil {
		j.skippedKeys = make(map[string]bool)
	}
	j.skippedKeys[key] = true
	j.skippedFiles = append(j.skippedFiles, sk)
}

// SkippedFiles returns the files the job's stage left out of its chunk, or
// out of the upload in direct mode, because they vanished, were replaced, or
// changed while they were read (#1766), in the order it left them out.
func (j *Job) SkippedFiles() []SkippedFile {
	j.archivedMu.Lock()
	defer j.archivedMu.Unlock()
	return slices.Clone(j.skippedFiles)
}

// skippedFile reports whether the job's stage left file out.
func (j *Job) skippedFile(file chunking.File) bool {
	j.archivedMu.Lock()
	defer j.archivedMu.Unlock()
	return j.skippedKeys[fileChecksumKey(file)]
}

// keptFiles is the job's chunk's files but those its stage left out.
func (j *Job) keptFiles() []chunking.File {
	j.archivedMu.Lock()
	defer j.archivedMu.Unlock()
	if len(j.skippedKeys) == 0 {
		return j.Chunk.Files
	}
	out := make([]chunking.File, 0, len(j.Chunk.Files))
	for _, f := range j.Chunk.Files {
		if !j.skippedKeys[fileChecksumKey(f)] {
			out = append(out, f)
		}
	}
	return out
}

// markNothingStored records that the archiver left every file of the job's
// chunk out (#1766), so it ended the chunk's archive with an error, and the
// upload stored nothing. The archiver marks it before it ends the archive,
// so an uploader that saw the archive fail sees it.
func (j *Job) markNothingStored() { j.nothingStored.Store(true) }

// storedNothing reports whether the archiver left every file of the job's
// chunk out (markNothingStored).
func (j *Job) storedNothing() bool { return j.nothingStored.Load() }

// everyFileSkippedError ends the archive of a chunk whose every file was left
// out (#1766): an upload of it would store an object that holds no file the
// manifest names, or holds only bytes read while they changed.
type everyFileSkippedError struct{ files []SkippedFile }

func (e *everyFileSkippedError) Error() string {
	details := make([]string, len(e.files))
	for i, f := range e.files {
		details[i] = f.Detail
	}
	return fmt.Sprintf("every file of the chunk was left out of the upload, so it is not stored: %s",
		strings.Join(details, "; "))
}

// SkippedFilesError is the error a command returns for a run that left
// files out (#1766): it stored and recorded every other file, and wrote its
// manifest, which doesn't list them. It exits 1.
type SkippedFilesError struct {
	// UploadID is the upload whose manifest leaves the files out.
	UploadID string
	// Files are the files left out, by path.
	Files []SkippedFile
}

// skippedNamed is how many skipped files an error or a warning names.
const skippedNamed = 10

func (e *SkippedFilesError) Error() string {
	return fmt.Sprintf("upload %s left out %s (%s); "+
		"its manifest records every other file. Run it again to store %s as %s then; to back up files "+
		"that are being written, upload from a filesystem snapshot",
		e.UploadID, leftOutFiles(len(e.Files)), skippedPaths(e.Files),
		plural(len(e.Files), "it", "them"), plural(len(e.Files), "it is", "they are"))
}

// leftOutFiles says how many files a run left out (#1766), and why.
func leftOutFiles(n int) string {
	if n == 1 {
		return "1 file that vanished, was replaced or changed while it was read"
	}
	return fmt.Sprintf("%d files that vanished, were replaced or changed while they were read", n)
}

// skippedPaths names the first skippedNamed of files by path, and counts the
// rest.
func skippedPaths(files []SkippedFile) string {
	names := make([]string, 0, min(len(files), skippedNamed))
	for _, f := range files[:min(len(files), skippedNamed)] {
		names = append(names, f.Path+": "+string(f.Reason))
	}
	s := strings.Join(names, ", ")
	if n := len(files) - skippedNamed; n > 0 {
		s += fmt.Sprintf(", and %d more", n)
	}
	return s
}

// SkippedError returns the error of a run that left files out (#1766), or
// nil when it left none out, or failed: a failed run's error is its own.
func (r *Result) SkippedError() *SkippedFilesError {
	if r == nil || !r.Success || len(r.SkippedFiles) == 0 {
		return nil
	}
	return &SkippedFilesError{UploadID: r.UploadID, Files: slices.Clone(r.SkippedFiles)}
}

// SkippedWarning is the warning a sync or ghostship cycle that left files out
// carries in its heartbeat (#1766): amber, as it stored the rest. Empty when
// it left none out.
func (r *Result) SkippedWarning() string {
	if r.SkippedError() == nil {
		return ""
	}
	n := len(r.SkippedFiles)
	return fmt.Sprintf("this cycle left out %s (%s); the next cycle stores %s as %s then",
		leftOutFiles(n), skippedPaths(r.SkippedFiles), plural(n, "it", "them"), plural(n, "it is", "they are"))
}

// DefaultMaxSkipPercent is the largest share of a run's files it may leave
// out (#1766) when MaxDeletePercent sets none: sync's default deletion cap
// (#1450). Files vanishing by the hundred, as when a share unmounts during
// the run, look like files being edited; past the cap the run fails as it
// did before, so a source that is partly gone isn't recorded as a backup.
const DefaultMaxSkipPercent = manifest.DefaultMaxDeletePercent

// SkipCapError is the error of a run that left out more than its share of
// files allows (#1766). It wrote no manifest, as a failed run doesn't.
type SkipCapError struct {
	// Skipped is how many files the run left out, Of how many it counted
	// them against, and MaxPercent the share it may leave out.
	Skipped, Of, MaxPercent int64
	// Files are the files left out.
	Files []SkippedFile
	// OptIn names what raises the cap, for a sync: its --max-delete-percent,
	// or a watch path's max_delete_percent. Empty for an upload, which takes
	// the default.
	OptIn string
}

func (e *SkipCapError) Error() string {
	raise := ""
	if e.OptIn != "" {
		raise = fmt.Sprintf("; if the source is changing that much, %s (100 turns the cap off) lets the run record what it stored", e.OptIn)
	}
	return fmt.Sprintf("refusing to record the upload: it left out %d of %d files (more than %d%%), which vanished, were "+
		"replaced or changed while they were read (%s). A source that is partly unmounted, or deleted while the run "+
		"reads it, looks like that, so no manifest was written. Check the source, then run it again%s",
		e.Skipped, e.Of, e.MaxPercent, skippedPaths(e.Files), raise)
}

// skipCap is the share of a run's files, in percent, it may leave out
// (#1766): MaxDeletePercent, or DefaultMaxSkipPercent when it sets none. 100
// or more turns the cap off.
func (c *PipelineConfig) skipCap() int64 {
	if c.MaxDeletePercent <= 0 {
		return DefaultMaxSkipPercent
	}
	return int64(c.MaxDeletePercent)
}

// skipCapOptIn names what raises the cap of a run of config (SkipCapError).
func (c *PipelineConfig) skipCapOptIn() string {
	switch c.SyncCycle {
	case resume.CycleSync:
		return "--max-delete-percent"
	case resume.CycleGhostship:
		return "the watch path's max_delete_percent (ghostship run's --max-delete-percent)"
	}
	return ""
}

// capSkipped fails r, a run that left out more of its files than its cap
// (skipCap) allows, before its manifest is written (#1766). The files are
// counted against the most the run knows the source holds: what its scan
// found, what it archived or sent with those it left out, and SourceFiles,
// the source's count when the run uploads only the files a sync found
// changed. A source that was unmounted or deleted while the run read it
// looks like files that vanished one by one; recording the rest as the
// backup would hide that, as a sync's deletion cap does for a source that
// is gone when it is scanned (#1450).
func (p *Pipeline) capSkipped(r *Result) {
	maxPct := p.config.skipCap()
	if !r.Success || len(r.SkippedFiles) == 0 || maxPct >= 100 {
		return
	}
	n := int64(len(r.SkippedFiles))
	of := r.TotalFiles + n
	for _, m := range []int64{r.Progress.TotalFiles, p.config.SourceFiles} {
		if m > of {
			of = m
		}
	}
	if n*100 <= maxPct*of {
		return
	}
	err := &SkipCapError{Skipped: n, Of: of, MaxPercent: maxPct, Files: slices.Clone(r.SkippedFiles),
		OptIn: p.config.skipCapOptIn()}
	r.Success = false
	r.Errors = append(r.Errors, err)
	p.mu.Lock()
	p.errors = append(p.errors, err)
	p.mu.Unlock()
}

// skippedCopies returns the files the dedup index recorded as copies of one
// in left, files the run left out (#1766). A copy has no object of its own:
// its entry points at its original's, which the run didn't store, so it is
// left out too, for the same reason.
//
// #2309: and the copies of an original the run stored as it was after it
// changed, since the scan hashed it (manifest.Builder.UnheldDuplicates). Its
// object doesn't hold their bytes, so they are left out as changed: the
// upload exited 0, and a restore of one failed. #2309 review: an original
// stored without a checksum (--no-file-checksums) is stat'd again first
// (recheckOriginals), as its entry can't show a rewrite in place that kept
// its size and set its modification time back.
func (p *Pipeline) skippedCopies(left []SkippedFile) []SkippedFile {
	out := p.copiesOfSkipped(left)
	if !p.dedupEnabled || p.dedupIndex == nil || p.manifestBuilder == nil {
		return out
	}
	index, ok := p.dedupIndex.(*manifest.FileDeduplicationIndex)
	builder, bok := p.manifestBuilder.(*manifest.Builder)
	if !ok || !bok {
		return out
	}
	listed := make(map[string]bool, len(left)+len(out))
	for _, f := range append(slices.Clone(left), out...) {
		listed[f.Path] = true
	}
	p.recheckOriginals(builder, index)
	for _, d := range builder.UnheldDuplicates(index) {
		if listed[d.Path] {
			continue
		}
		listed[d.Path] = true
		out = append(out, SkippedFile{Path: d.Path, Reason: SkipChanged,
			Detail: fmt.Sprintf("a copy of %s, which changed after it was hashed, "+
				"so no object is known to hold the copy's bytes: %s", d.Original, d.Change)})
	}
	return out
}

// recheckOriginals stats each original the builder records as stored
// without a checksum again, and records in index any change since it was
// hashed (manifest.Builder.UncheckedOriginals, #2309 review). It opens each
// as the archiver does (probeContainedSourceFile), below the root the run
// holds (#2273 review), on the run's mounts. On a volume that keeps no
// status change time (statusChangeTime: FAT, exFAT), a rewrite that kept the
// size and set the modification time back isn't seen.
func (p *Pipeline) recheckOriginals(builder *manifest.Builder, index *manifest.FileDeduplicationIndex) {
	mounts := p.runMounts()
	for _, loc := range builder.UncheckedOriginals(index) {
		info, err := statSource(p.config.SourcePath, loc.Path, mounts)
		index.RecheckOriginal(loc, info, err)
	}
}

// runMounts is the run's mounts (#1732 review round 6), which hold its
// source root (#2273): its scanner's; nil before the run starts its stages.
func (p *Pipeline) runMounts() *smbMounts {
	if p.scanner == nil || p.scanner.config == nil {
		return nil
	}
	return p.scanner.config.mounts
}

// statSource is the stat of the source file at path, opened below root on
// mounts, with its change time on Windows too (changetime.Stat, #2418).
func statSource(root, path string, mounts *smbMounts) (os.FileInfo, error) {
	f, err := probeContainedSourceFile(root, path, "", mounts)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return changetime.Stat(f)
}

// copiesOfSkipped is skippedCopies' copies of the files in left.
func (p *Pipeline) copiesOfSkipped(left []SkippedFile) []SkippedFile {
	if len(left) == 0 || !p.dedupEnabled || p.dedupIndex == nil || p.manifestBuilder == nil {
		return nil
	}
	index, ok := p.dedupIndex.(*manifest.FileDeduplicationIndex)
	builder, bok := p.manifestBuilder.(*manifest.Builder)
	if !ok || !bok {
		return nil
	}
	byPath := make(map[string]SkippedFile, len(left))
	for _, f := range left {
		byPath[f.Path] = f
	}
	var out []SkippedFile
	for _, f := range builder.Build().Files {
		if !f.IsDuplicate || f.S3Key != "" {
			continue
		}
		loc := index.FindFile(f.DuplicateOfHash)
		if loc == nil {
			continue
		}
		orig, ok := byPath[loc.Path]
		if !ok {
			continue
		}
		out = append(out, SkippedFile{Path: f.Path, Reason: orig.Reason,
			Detail: fmt.Sprintf("a copy of %s, which was left out, so no object holds its bytes: %s", orig.Path, orig.Detail)})
	}
	return out
}

// skippedEntryKeys returns the manifest entry keys (path#part) of files.
func skippedEntryKeys(files []SkippedFile) map[string]bool {
	if len(files) == 0 {
		return nil
	}
	keys := make(map[string]bool, len(files))
	for _, f := range files {
		keys[f.Path+"#0"] = true // a whole file's: a split file's part isn't left out (skipWhole)
	}
	return keys
}

// skippedScanBytes is the scan's size of the files the job's stage left out.
func (j *Job) skippedScanBytes() int64 {
	j.archivedMu.Lock()
	defer j.archivedMu.Unlock()
	var n int64
	for _, f := range j.Chunk.Files {
		if j.skippedKeys[fileChecksumKey(f)] {
			n += f.Size
		}
	}
	return n
}

// deleteSkippedObjects deletes the direct objects of files the run left out
// because they changed during each PUT (#1766): a PUT stored one (#2311),
// which the manifest doesn't name. It runs once the final manifest is
// stored. One it can't delete, or doesn't try to, is said on stderr and
// counted in the run's result (Undeleted), so the budget books it: a
// ghostship writer's role can't delete, by design, nor does a run with
// CleanupOnFailure off.
func (p *Pipeline) deleteSkippedObjects(ctx context.Context) {
	objects := make(map[string]skippedObject)
	var keys []string
	for _, f := range p.skipped {
		if f.object != nil {
			if _, dup := objects[f.object.key]; !dup {
				keys = append(keys, f.object.key)
			}
			objects[f.object.key] = *f.object
		}
	}
	if len(keys) == 0 || !p.config.UseRealS3 {
		return
	}
	left := func(key, why string) {
		o := objects[key]
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Left s3://%s/%s, the object of a file the run left out because it changed while "+
			"it was uploaded, %s. No manifest lists it, and it is stored and billed until you delete it; the "+
			"budget counts it\n", p.config.S3Bucket, key, why)
		p.noteUndeletedIn(o.class, ClassTotal{Bytes: o.size, Stored: o.size, Objects: 1})
	}
	client, ok := p.config.S3Client.(*s3.Client)
	if !ok || client == nil || !p.config.CleanupOnFailure || p.config.SyncCycle == resume.CycleGhostship {
		for _, key := range keys {
			left(key, "which this run doesn't delete")
		}
		return
	}
	done, failed, err := manifest.DeleteConfirmed(ctx, client, p.config.S3Bucket, keys, nil)
	confirmed := make(map[string]bool, len(done))
	for _, k := range done {
		confirmed[k] = true
	}
	why := manifest.FailedOf(failed)
	for _, key := range keys {
		switch {
		case confirmed[key]:
		case err != nil:
			left(key, "which it couldn't delete: "+manifest.DeleteCause(err).Error())
		default:
			left(key, "which it couldn't delete: "+why[key])
		}
	}
}
