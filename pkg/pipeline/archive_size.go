package pipeline

import (
	"fmt"
	"sync"
	"time"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/internal/version"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// archivedFile is what the archiver actually wrote for a file that changed
// between the scan and the archive.
type archivedFile struct {
	size    int64
	modTime time.Time
}

// setArchived records that the file under key was archived with size and
// modTime rather than the scanned values (#910). Safe for concurrent use.
func (j *Job) setArchived(key string, size int64, modTime time.Time) {
	j.archivedMu.Lock()
	defer j.archivedMu.Unlock()
	if j.archived == nil {
		j.archived = make(map[string]archivedFile)
	}
	j.archived[key] = archivedFile{size: size, modTime: modTime}
}

// boundFiles lists the chunk's files for the manifest, with the size and
// modification time that were archived (#910).
//
// The manifest used to keep the scan-time size of a file that changed before it
// was archived, while the tar held its new length. Frame restore slices the
// manifest size, so a shrunk file was padded with the next file's bytes (with
// --no-file-checksums nothing noticed) and a grown one was cut short. Recording
// what was archived keeps the entry and the tar in agreement; a later sync sees
// the newer modification time and uploads the file again.
//
// #1766: a file the archiver left out isn't listed, so the manifest doesn't
// bind it to the chunk, which holds none of its bytes, or holds bytes read
// while it changed.
func (j *Job) boundFiles() []manifest.ChunkFile {
	files := j.keptFiles()
	out := chunkFiles(files)
	j.archivedMu.Lock()
	defer j.archivedMu.Unlock()
	for i, f := range files {
		if a, ok := j.archived[fileChecksumKey(f)]; ok {
			out[i].Size = a.size
			out[i].ModTime = a.modTime
		}
	}
	return out
}

// noteArchivedSize records the archived size and modification time of a whole
// (unsplit) file when they differ from the scan.
func noteArchivedSize(job *Job, file chunking.File, size int64, modTime time.Time) {
	if job == nil || file.TotalParts > 1 {
		return
	}
	if size != file.Size || !modTime.Equal(file.ModTime) {
		job.setArchived(fileChecksumKey(file), size, modTime)
	}
}

// setArchivedBytes records n, the file bytes the archiver wrote to the job's
// chunk (#1820). The archiver sets it before the archive's EOF, so an
// uploader that has read the archive sees it.
func (j *Job) setArchivedBytes(n int64) {
	j.archivedMu.Lock()
	defer j.archivedMu.Unlock()
	j.archivedBytes, j.archivedBytesSet = n, true
}

// setPadded records that the archiver writes an archive padding member to
// the job's chunk, before it writes any of it.
func (j *Job) setPadded() {
	j.archivedMu.Lock()
	defer j.archivedMu.Unlock()
	j.padded = true
}

// chunkWriter is what the job's chunk entry records as its writer
// (ChunkEntry.WrittenBy): this release, so a restore and a verify --deep
// bound its decode by the sizes the entry records (#2701), or "" for a chunk
// holding an archive padding member, which isn't bounded, as no chunk an
// earlier release wrote is.
//
// The #2716 review, round 3: the entry's UncompressedSize is the file bytes
// archived (setArchivedBytes), and the padding member is written after them,
// up to MaxPaddingRatio of the archive. The bound allows twice the file bytes
// and 8 MiB, so a ratio over about a half made an intact chunk fail every
// restore and verify --deep. No field of the entry records the padding.
func (j *Job) chunkWriter() string {
	j.archivedMu.Lock()
	defer j.archivedMu.Unlock()
	if j.padded {
		return ""
	}
	return version.Version
}

// uncompressedSize returns the file bytes the job's chunk holds: what the
// archiver wrote (#1820), or the scan's sum for a job no archiver wrote.
//
// The chunk's manifest entry and its shard's stats recorded the scan's sum,
// while #910 archives a file at its size when it is read. A file that grew
// between the two made the manifest's compression ratio too high, and could
// make validation say the chunk's compressed size exceeds its uncompressed
// size.
func (j *Job) uncompressedSize() int64 {
	j.archivedMu.Lock()
	defer j.archivedMu.Unlock()
	if j.archivedBytesSet {
		return j.archivedBytes
	}
	return j.Chunk.TotalSize
}

// warnChangedSize says on stderr, once a file, that file was archived at size
// rather than the size the scan found (#1820). The version stores the file as
// it was read, and a file still being written then is stored part written.
// A split file's part can't be re-cut, so a split file that changed size fails
// its chunk instead.
func (s *ArchiverStage) warnChangedSize(file chunking.File, size int64) {
	warnChangedSizeOnce(&s.warnedSize, file, size)
}

// warnChangedSize is the archiver's warning for a file uploaded as its own
// object (#1822 review round 1), which is sent at its size when it is read
// (#1015).
func (s *DirectUploaderStage) warnChangedSize(file chunking.File, size int64) {
	warnChangedSizeOnce(&s.warnedSize, file, size)
}

// warnChangedSizeOnce is warnChangedSize, once a path in warned.
func warnChangedSizeOnce(warned *sync.Map, file chunking.File, size int64) {
	if file.TotalParts > 1 || size == file.Size {
		return
	}
	if _, said := warned.LoadOrStore(file.Path, true); said {
		return
	}
	_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  %q changed size during the upload (%d bytes when scanned, %d when read): "+
		"this version stores it as it was read, so if it was still being written, upload it again when it is complete\n",
		file.Path, file.Size, size)
}
